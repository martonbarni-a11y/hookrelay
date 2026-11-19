// Package delivery sends pending deliveries to endpoints and schedules
// retries.
package delivery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/martonbarni-a11y/hookrelay/internal/signature"
	"github.com/martonbarni-a11y/hookrelay/internal/store"
)

// Options configures a Worker. Zero values are replaced with defaults.
type Options struct {
	// Concurrency is the number of deliveries sent in parallel.
	Concurrency int
	// PollInterval is how often the worker checks for due deliveries when
	// it has not been notified of new work.
	PollInterval time.Duration
	// Lease is how long a claimed delivery stays reserved for this worker.
	// It must be longer than RequestTimeout.
	Lease time.Duration
	// MaxAttempts is the number of attempts before a delivery is marked
	// failed.
	MaxAttempts int
	// RequestTimeout bounds each HTTP request.
	RequestTimeout time.Duration
	Backoff        Backoff
}

func (o *Options) setDefaults() {
	if o.Concurrency <= 0 {
		o.Concurrency = 8
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = 10 * time.Second
	}
	if o.Lease <= 0 {
		o.Lease = 2 * time.Minute
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 10
	}
	if o.Backoff.Base <= 0 {
		o.Backoff.Base = 5 * time.Second
	}
	if o.Backoff.Max <= 0 {
		o.Backoff.Max = time.Hour
	}
}

// Worker claims due deliveries from the store and sends them with a pool of
// goroutines.
type Worker struct {
	store  store.Store
	opts   Options
	log    *slog.Logger
	client *http.Client
	wake   chan struct{}
	now    func() time.Time
}

// NewWorker returns a Worker. Call Run to start it.
func NewWorker(st store.Store, opts Options, log *slog.Logger) *Worker {
	opts.setDefaults()
	return &Worker{
		store: st,
		opts:  opts,
		log:   log,
		client: &http.Client{
			// A redirect is treated as the endpoint's answer rather than
			// followed, so a delivery never lands somewhere other than the
			// URL the subscriber registered.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		wake: make(chan struct{}, 1),
		now:  time.Now,
	}
}

// Notify tells the worker that new deliveries exist, so it polls right away
// instead of waiting for the next tick. It never blocks.
func (w *Worker) Notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run polls for due deliveries until ctx is cancelled. When it returns, all
// in-flight deliveries have finished and been recorded.
func (w *Worker) Run(ctx context.Context) {
	jobs := make(chan store.Job)
	var wg sync.WaitGroup

	// In-flight requests keep running after shutdown begins; the request
	// timeout bounds how long that can take. Cutting them off would turn
	// deliveries that were about to succeed into needless retries.
	sendCtx := context.WithoutCancel(ctx)
	for range w.opts.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				w.Deliver(sendCtx, job)
			}
		}()
	}
	defer func() {
		close(jobs)
		wg.Wait()
	}()

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-w.wake:
		}

		next := w.opts.PollInterval
		if n := w.poll(ctx, jobs); n == w.opts.Concurrency {
			// A full batch suggests more work is waiting.
			next = 0
		}
		timer.Reset(next)
	}
}

// poll claims one batch and hands it to the workers. It returns how many
// jobs were handed over.
func (w *Worker) poll(ctx context.Context, jobs chan<- store.Job) int {
	now := w.now()
	claimed, err := w.store.ClaimDue(ctx, now, w.opts.Concurrency, now.Add(w.opts.Lease))
	if err != nil {
		if ctx.Err() == nil {
			w.log.Error("claim deliveries", "err", err)
		}
		return 0
	}
	for i, job := range claimed {
		select {
		case jobs <- job:
		case <-ctx.Done():
			// Jobs not handed over keep their lease and are picked up
			// again once it expires.
			return i
		}
	}
	return len(claimed)
}

// Deliver makes one attempt at job and records the outcome.
func (w *Worker) Deliver(ctx context.Context, job store.Job) {
	attempt := job.Attempts + 1
	log := w.log.With(
		"delivery_id", job.DeliveryID,
		"event_id", job.EventID,
		"endpoint_id", job.EndpointID,
		"attempt", attempt,
	)

	start := w.now()
	code, err := w.send(ctx, job, start)
	res := store.AttemptResult{DeliveryID: job.DeliveryID, StatusCode: code, At: w.now()}
	res.NextAttemptAt = res.At

	switch {
	case err == nil:
		res.Status = store.StatusSucceeded
		log.Info("delivered", "status", code, "duration", res.At.Sub(start))
	case attempt >= w.opts.MaxAttempts:
		res.Status = store.StatusFailed
		res.Error = truncate(err.Error(), 500)
		log.Warn("delivery failed permanently", "err", err)
	default:
		delay := w.opts.Backoff.Delay(attempt)
		res.Status = store.StatusPending
		res.Error = truncate(err.Error(), 500)
		res.NextAttemptAt = res.At.Add(delay)
		log.Info("delivery failed, will retry", "err", err, "retry_in", delay.Round(time.Millisecond))
	}

	// ErrNotFound means the endpoint was deleted while we were sending,
	// which is fine.
	if err := w.store.RecordAttempt(ctx, res); err != nil && !errors.Is(err, store.ErrNotFound) {
		log.Error("record attempt", "err", err)
	}
}

func (w *Worker) send(ctx context.Context, job store.Job, now time.Time) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, w.opts.RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, job.EndpointURL, bytes.NewReader(job.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hookrelay/1.0")
	req.Header.Set("Hookrelay-Event-Id", job.EventID)
	req.Header.Set("Hookrelay-Event-Type", job.EventType)
	req.Header.Set("Hookrelay-Delivery-Id", job.DeliveryID)
	req.Header.Set(signature.Header, signature.Sign(job.Secret, now.Unix(), job.Payload))

	resp, err := w.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	// Drain (a bounded amount of) the body so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("endpoint responded %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return resp.StatusCode, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
