package store

import "context"

// TruncateForTest empties every table. It is defined in a _test.go file, so
// it only exists in test builds.
func (p *Postgres) TruncateForTest(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, `TRUNCATE deliveries, events, endpoints`)
	return err
}
