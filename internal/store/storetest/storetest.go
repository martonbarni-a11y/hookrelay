// Package storetest is a contract test suite that every store.Store
// implementation must pass. Running the same tests against the in-memory
// store and PostgreSQL keeps the two from drifting apart.
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/martonbarni-a11y/hookrelay/internal/store"
)

// Run runs the suite. newStore must return an empty store.
func Run(t *testing.T, newStore func(t *testing.T) store.Store) {
	tests := []struct {
		name string
		fn   func(t *testing.T, s store.Store)
	}{
		{"EndpointLifecycle", testEndpointLifecycle},
		{"CreateEventFansOutToSubscribers", testFanOut},
		{"ClaimDueRespectsScheduleAndLease", testClaimAndLease},
		{"RecordAttempt", testRecordAttempt},
		{"DeleteEndpointRemovesDeliveries", testDeleteCascades},
		{"ListEventsNewestFirst", testListEvents},
		{"Stats", testStats},
		{"ConcurrentClaimsNeverOverlap", testConcurrentClaims},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.fn(t, newStore(t)) })
	}
}

var base = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func mustCreateEndpoint(t *testing.T, s store.Store, types ...string) store.Endpoint {
	t.Helper()
	ep := store.Endpoint{
		ID:         store.NewID("ep"),
		URL:        "https://example.com/hooks",
		EventTypes: types,
		Secret:     "whsec_test_secret_1234",
		CreatedAt:  base,
	}
	if err := s.CreateEndpoint(context.Background(), ep); err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	return ep
}

func mustCreateEvent(t *testing.T, s store.Store, typ string, at time.Time) (store.Event, []store.Delivery) {
	t.Helper()
	ev := store.Event{
		ID:        store.NewID("evt"),
		Type:      typ,
		Payload:   json.RawMessage(`{"order_id":42,"total":"19.99"}`),
		CreatedAt: at,
	}
	ds, err := s.CreateEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	return ev, ds
}

func mustDeliveries(t *testing.T, s store.Store, eventIDs ...string) []store.Delivery {
	t.Helper()
	ds, err := s.ListDeliveries(context.Background(), eventIDs...)
	if err != nil {
		t.Fatalf("ListDeliveries: %v", err)
	}
	return ds
}

func mustClaim(t *testing.T, s store.Store, now time.Time, limit int) []store.Job {
	t.Helper()
	jobs, err := s.ClaimDue(context.Background(), now, limit, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	return jobs
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("invalid JSON %q: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("invalid JSON %q: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func testEndpointLifecycle(t *testing.T, s store.Store) {
	ctx := context.Background()
	a := mustCreateEndpoint(t, s, "order.paid")
	mustCreateEndpoint(t, s)

	got, err := s.GetEndpoint(ctx, a.ID)
	if err != nil {
		t.Fatalf("GetEndpoint: %v", err)
	}
	if got.URL != a.URL || got.Secret != a.Secret || !slices.Equal(got.EventTypes, a.EventTypes) {
		t.Errorf("GetEndpoint = %+v, want %+v", got, a)
	}

	all, err := s.ListEndpoints(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListEndpoints = %d endpoints, %v; want 2", len(all), err)
	}

	if err := s.DeleteEndpoint(ctx, a.ID); err != nil {
		t.Fatalf("DeleteEndpoint: %v", err)
	}
	if _, err := s.GetEndpoint(ctx, a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetEndpoint after delete: err = %v, want ErrNotFound", err)
	}
	if err := s.DeleteEndpoint(ctx, a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("second DeleteEndpoint: err = %v, want ErrNotFound", err)
	}
}

func testFanOut(t *testing.T, s store.Store) {
	everything := mustCreateEndpoint(t, s)
	exact := mustCreateEndpoint(t, s, "order.paid", "order.refunded")
	wildcard := mustCreateEndpoint(t, s, "*")
	mustCreateEndpoint(t, s, "user.created")

	ev, created := mustCreateEvent(t, s, "order.paid", base)
	if len(created) != 3 {
		t.Fatalf("CreateEvent made %d deliveries, want 3", len(created))
	}

	stored := mustDeliveries(t, s, ev.ID)
	var endpointIDs []string
	for _, d := range stored {
		if d.Status != store.StatusPending || d.Attempts != 0 {
			t.Errorf("new delivery %s: status=%s attempts=%d, want pending/0", d.ID, d.Status, d.Attempts)
		}
		endpointIDs = append(endpointIDs, d.EndpointID)
	}
	slices.Sort(endpointIDs)
	want := []string{everything.ID, exact.ID, wildcard.ID}
	slices.Sort(want)
	if !slices.Equal(endpointIDs, want) {
		t.Errorf("deliveries go to %v, want %v", endpointIDs, want)
	}

	got, err := s.GetEvent(context.Background(), ev.ID)
	if err != nil {
		t.Fatalf("GetEvent: %v", err)
	}
	if got.Type != ev.Type || !sameJSON(t, got.Payload, ev.Payload) {
		t.Errorf("GetEvent = %+v, want %+v", got, ev)
	}
	if _, err := s.GetEvent(context.Background(), "evt_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetEvent(missing): err = %v, want ErrNotFound", err)
	}
}

func testClaimAndLease(t *testing.T, s store.Store) {
	ep := mustCreateEndpoint(t, s)
	ev, _ := mustCreateEvent(t, s, "order.paid", base)

	if jobs := mustClaim(t, s, base.Add(-time.Second), 10); len(jobs) != 0 {
		t.Fatalf("claimed %d jobs before they were due", len(jobs))
	}

	jobs := mustClaim(t, s, base, 10)
	if len(jobs) != 1 {
		t.Fatalf("claimed %d jobs, want 1", len(jobs))
	}
	j := jobs[0]
	if j.EventID != ev.ID || j.EventType != ev.Type || j.EndpointURL != ep.URL || j.Secret != ep.Secret || j.Attempts != 0 {
		t.Errorf("job = %+v", j)
	}
	if !sameJSON(t, j.Payload, ev.Payload) {
		t.Errorf("job payload = %s, want %s", j.Payload, ev.Payload)
	}

	// mustClaim leases for one minute.
	if again := mustClaim(t, s, base.Add(30*time.Second), 10); len(again) != 0 {
		t.Errorf("claimed a leased job again during its lease")
	}
	if again := mustClaim(t, s, base.Add(time.Minute), 10); len(again) != 1 {
		t.Errorf("job was not claimable after its lease expired")
	}
}

func testRecordAttempt(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustCreateEndpoint(t, s)
	ev, _ := mustCreateEvent(t, s, "order.paid", base)
	job := mustClaim(t, s, base, 1)[0]

	retryAt := base.Add(10 * time.Second)
	if err := s.RecordAttempt(ctx, store.AttemptResult{
		DeliveryID: job.DeliveryID, Status: store.StatusPending,
		StatusCode: 503, Error: "endpoint responded 503",
		NextAttemptAt: retryAt, At: base,
	}); err != nil {
		t.Fatalf("RecordAttempt: %v", err)
	}
	d := mustDeliveries(t, s, ev.ID)[0]
	if d.Status != store.StatusPending || d.Attempts != 1 || d.LastStatusCode != 503 || d.LastError == "" {
		t.Errorf("after failed attempt: %+v", d)
	}
	if !d.NextAttemptAt.Equal(retryAt) {
		t.Errorf("NextAttemptAt = %v, want %v", d.NextAttemptAt, retryAt)
	}

	if jobs := mustClaim(t, s, base.Add(5*time.Second), 1); len(jobs) != 0 {
		t.Errorf("claimed a delivery before its retry time")
	}
	job = mustClaim(t, s, retryAt, 1)[0]
	if job.Attempts != 1 {
		t.Errorf("retried job Attempts = %d, want 1", job.Attempts)
	}

	if err := s.RecordAttempt(ctx, store.AttemptResult{
		DeliveryID: job.DeliveryID, Status: store.StatusSucceeded,
		StatusCode: 204, NextAttemptAt: retryAt, At: retryAt,
	}); err != nil {
		t.Fatalf("RecordAttempt: %v", err)
	}
	d = mustDeliveries(t, s, ev.ID)[0]
	if d.Status != store.StatusSucceeded || d.Attempts != 2 || d.LastStatusCode != 204 || d.LastError != "" {
		t.Errorf("after success: %+v", d)
	}
	if jobs := mustClaim(t, s, base.Add(24*time.Hour), 10); len(jobs) != 0 {
		t.Errorf("claimed a delivery that already succeeded")
	}

	err := s.RecordAttempt(ctx, store.AttemptResult{DeliveryID: "dlv_missing", Status: store.StatusFailed, At: base})
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("RecordAttempt(missing): err = %v, want ErrNotFound", err)
	}
}

func testDeleteCascades(t *testing.T, s store.Store) {
	ep := mustCreateEndpoint(t, s)
	ev, _ := mustCreateEvent(t, s, "order.paid", base)
	if err := s.DeleteEndpoint(context.Background(), ep.ID); err != nil {
		t.Fatalf("DeleteEndpoint: %v", err)
	}
	if ds := mustDeliveries(t, s, ev.ID); len(ds) != 0 {
		t.Errorf("%d deliveries left after deleting their endpoint", len(ds))
	}
	if jobs := mustClaim(t, s, base, 10); len(jobs) != 0 {
		t.Errorf("claimed a job for a deleted endpoint")
	}
}

func testListEvents(t *testing.T, s store.Store) {
	mustCreateEvent(t, s, "a", base)
	second, _ := mustCreateEvent(t, s, "b", base.Add(time.Second))
	third, _ := mustCreateEvent(t, s, "c", base.Add(2*time.Second))

	evs, err := s.ListEvents(context.Background(), 2)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 2 || evs[0].ID != third.ID || evs[1].ID != second.ID {
		t.Errorf("ListEvents(2) returned the wrong events: %+v", evs)
	}
}

func testStats(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustCreateEndpoint(t, s)
	mustCreateEndpoint(t, s)
	mustCreateEvent(t, s, "order.paid", base)
	jobs := mustClaim(t, s, base, 1)
	if err := s.RecordAttempt(ctx, store.AttemptResult{
		DeliveryID: jobs[0].DeliveryID, Status: store.StatusFailed, StatusCode: 500, Error: "boom", NextAttemptAt: base, At: base,
	}); err != nil {
		t.Fatalf("RecordAttempt: %v", err)
	}

	got, err := s.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	want := store.Stats{Endpoints: 2, Events: 1, Pending: 1, Failed: 1}
	if got != want {
		t.Errorf("Stats = %+v, want %+v", got, want)
	}
}

// testConcurrentClaims checks the property the queue depends on: however
// many workers claim at once, each delivery is handed out exactly once.
func testConcurrentClaims(t *testing.T, s store.Store) {
	for range 3 {
		mustCreateEndpoint(t, s)
	}
	for i := range 10 {
		mustCreateEvent(t, s, "order.paid", base.Add(time.Duration(i)*time.Millisecond))
	}
	const total = 30

	var (
		mu      sync.Mutex
		claimed = map[string]int{}
		wg      sync.WaitGroup
	)
	now := base.Add(time.Second)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				jobs, err := s.ClaimDue(context.Background(), now, 4, now.Add(time.Hour))
				if err != nil {
					t.Errorf("ClaimDue: %v", err)
					return
				}
				if len(jobs) == 0 {
					return
				}
				mu.Lock()
				for _, j := range jobs {
					claimed[j.DeliveryID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(claimed) != total {
		t.Errorf("claimed %d distinct deliveries, want %d", len(claimed), total)
	}
	for id, n := range claimed {
		if n != 1 {
			t.Errorf("delivery %s was claimed %d times", id, n)
		}
	}
}
