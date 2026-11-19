package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrationLockID is an arbitrary constant used with pg_advisory_xact_lock so
// that several instances starting at once apply migrations one at a time.
const migrationLockID = 727274

// Postgres is a Store backed by PostgreSQL. The deliveries table doubles as
// the work queue: workers claim rows with FOR UPDATE SKIP LOCKED.
type Postgres struct {
	pool *pgxpool.Pool
}

var _ Store = (*Postgres)(nil)

// NewPostgres connects to databaseURL and applies any pending migrations.
func NewPostgres(ctx context.Context, databaseURL string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	p := &Postgres{pool: pool}
	if err := p.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return p, nil
}

// Close releases all database connections.
func (p *Postgres) Close() { p.pool.Close() }

func (p *Postgres) migrate(ctx context.Context) error {
	files, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(files)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name       TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return err
	}

	for _, file := range files {
		name := path.Base(file)
		var applied bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, name,
		).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		sql, err := migrationsFS.ReadFile(file)
		if err != nil {
			return err
		}
		// No arguments, so pgx uses the simple protocol, which allows
		// several statements in one file.
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

type scanner interface {
	Scan(dest ...any) error
}

const endpointColumns = `id, url, event_types, secret, created_at`

func scanEndpoint(row scanner) (Endpoint, error) {
	var ep Endpoint
	err := row.Scan(&ep.ID, &ep.URL, &ep.EventTypes, &ep.Secret, &ep.CreatedAt)
	return ep, err
}

func (p *Postgres) CreateEndpoint(ctx context.Context, ep Endpoint) error {
	types := ep.EventTypes
	if types == nil {
		types = []string{}
	}
	_, err := p.pool.Exec(ctx,
		`INSERT INTO endpoints (`+endpointColumns+`) VALUES ($1, $2, $3, $4, $5)`,
		ep.ID, ep.URL, types, ep.Secret, ep.CreatedAt)
	return err
}

func (p *Postgres) GetEndpoint(ctx context.Context, id string) (Endpoint, error) {
	ep, err := scanEndpoint(p.pool.QueryRow(ctx,
		`SELECT `+endpointColumns+` FROM endpoints WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Endpoint{}, ErrNotFound
	}
	return ep, err
}

func (p *Postgres) ListEndpoints(ctx context.Context) ([]Endpoint, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT `+endpointColumns+` FROM endpoints ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Endpoint, error) {
		return scanEndpoint(row)
	})
}

func (p *Postgres) DeleteEndpoint(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM endpoints WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) CreateEvent(ctx context.Context, ev Event) ([]Delivery, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit

	if _, err := tx.Exec(ctx,
		`INSERT INTO events (id, type, payload, created_at) VALUES ($1, $2, $3, $4)`,
		ev.ID, ev.Type, string(ev.Payload), ev.CreatedAt,
	); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT id FROM endpoints
		WHERE cardinality(event_types) = 0
		   OR $1 = ANY (event_types)
		   OR '*' = ANY (event_types)
		ORDER BY created_at, id`, ev.Type)
	if err != nil {
		return nil, err
	}
	endpointIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}

	deliveries := make([]Delivery, 0, len(endpointIDs))
	for _, endpointID := range endpointIDs {
		d := Delivery{
			ID:            NewID("dlv"),
			EventID:       ev.ID,
			EndpointID:    endpointID,
			Status:        StatusPending,
			NextAttemptAt: ev.CreatedAt,
			CreatedAt:     ev.CreatedAt,
			UpdatedAt:     ev.CreatedAt,
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO deliveries (id, event_id, endpoint_id, status, next_attempt_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			d.ID, d.EventID, d.EndpointID, string(d.Status), d.NextAttemptAt, d.CreatedAt, d.UpdatedAt,
		); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, d)
	}
	return deliveries, tx.Commit(ctx)
}

const eventColumns = `id, type, payload, created_at`

func scanEvent(row scanner) (Event, error) {
	var ev Event
	var payload []byte
	err := row.Scan(&ev.ID, &ev.Type, &payload, &ev.CreatedAt)
	ev.Payload = payload
	return ev, err
}

func (p *Postgres) GetEvent(ctx context.Context, id string) (Event, error) {
	ev, err := scanEvent(p.pool.QueryRow(ctx,
		`SELECT `+eventColumns+` FROM events WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, ErrNotFound
	}
	return ev, err
}

func (p *Postgres) ListEvents(ctx context.Context, limit int) ([]Event, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT `+eventColumns+` FROM events ORDER BY created_at DESC, id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		return scanEvent(row)
	})
}

const deliveryColumns = `id, event_id, endpoint_id, status, attempts, next_attempt_at,
	last_status_code, last_error, created_at, updated_at`

func scanDelivery(row scanner) (Delivery, error) {
	var d Delivery
	var status string
	err := row.Scan(&d.ID, &d.EventID, &d.EndpointID, &status, &d.Attempts, &d.NextAttemptAt,
		&d.LastStatusCode, &d.LastError, &d.CreatedAt, &d.UpdatedAt)
	d.Status = DeliveryStatus(status)
	return d, err
}

func (p *Postgres) ListDeliveries(ctx context.Context, eventIDs ...string) ([]Delivery, error) {
	if len(eventIDs) == 0 {
		return nil, nil
	}
	rows, err := p.pool.Query(ctx,
		`SELECT `+deliveryColumns+` FROM deliveries WHERE event_id = ANY ($1) ORDER BY created_at, id`,
		eventIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Delivery, error) {
		return scanDelivery(row)
	})
}

// ClaimDue selects due rows with FOR UPDATE SKIP LOCKED, so concurrent
// workers (in this process or in other instances) each get different rows
// without waiting on each other. Pushing next_attempt_at to leaseUntil is
// what keeps a row claimed after this transaction commits.
func (p *Postgres) ClaimDue(ctx context.Context, now time.Time, limit int, leaseUntil time.Time) ([]Job, error) {
	rows, err := p.pool.Query(ctx, `
		WITH due AS (
			SELECT id FROM deliveries
			WHERE status = 'pending' AND next_attempt_at <= $1
			ORDER BY next_attempt_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		), claimed AS (
			UPDATE deliveries d
			SET next_attempt_at = $3, updated_at = $1
			FROM due
			WHERE d.id = due.id
			RETURNING d.id, d.event_id, d.endpoint_id, d.attempts
		)
		SELECT c.id, c.event_id, ev.type, ev.payload, c.endpoint_id, ep.url, ep.secret, c.attempts
		FROM claimed c
		JOIN events ev ON ev.id = c.event_id
		JOIN endpoints ep ON ep.id = c.endpoint_id`,
		now, limit, leaseUntil)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Job, error) {
		var j Job
		var payload []byte
		err := row.Scan(&j.DeliveryID, &j.EventID, &j.EventType, &payload,
			&j.EndpointID, &j.EndpointURL, &j.Secret, &j.Attempts)
		j.Payload = payload
		return j, err
	})
}

func (p *Postgres) RecordAttempt(ctx context.Context, res AttemptResult) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE deliveries
		SET status = $2,
		    attempts = attempts + 1,
		    last_status_code = $3,
		    last_error = $4,
		    next_attempt_at = $5,
		    updated_at = $6
		WHERE id = $1`,
		res.DeliveryID, string(res.Status), res.StatusCode, res.Error, res.NextAttemptAt, res.At)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	err := p.pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM endpoints),
			(SELECT count(*) FROM events),
			count(*) FILTER (WHERE status = 'pending'),
			count(*) FILTER (WHERE status = 'succeeded'),
			count(*) FILTER (WHERE status = 'failed')
		FROM deliveries`,
	).Scan(&s.Endpoints, &s.Events, &s.Pending, &s.Succeeded, &s.Failed)
	return s, err
}
