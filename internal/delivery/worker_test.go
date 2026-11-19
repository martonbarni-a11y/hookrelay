package delivery

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/martonbarni-a11y/hookrelay/internal/signature"
	"github.com/martonbarni-a11y/hookrelay/internal/store"
)

type captured struct {
	header http.Header
	body   []byte
}

// receiver starts a test endpoint that answers with the given status codes
// in order (repeating the last one) and reports each request it receives.
func receiver(t *testing.T, codes ...int) (*httptest.Server, <-chan captured) {
	t.Helper()
	requests := make(chan captured, 100)
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- captured{header: r.Header.Clone(), body: body}
		mu.Lock()
		code := codes[min(calls, len(codes)-1)]
		calls++
		mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv, requests
}

func setup(t *testing.T, url string) (*store.Memory, store.Endpoint, store.Event) {
	t.Helper()
	ctx := context.Background()
	st := store.NewMemory()
	ep := store.Endpoint{ID: store.NewID("ep"), URL: url, Secret: "whsec_test_secret_1234", CreatedAt: time.Now()}
	if err := st.CreateEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	ev := store.Event{ID: store.NewID("evt"), Type: "order.paid", Payload: json.RawMessage(`{"order_id":42}`), CreatedAt: time.Now()}
	if _, err := st.CreateEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	return st, ep, ev
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func claimOne(t *testing.T, st store.Store, now time.Time) store.Job {
	t.Helper()
	jobs, err := st.ClaimDue(context.Background(), now, 1, now.Add(time.Minute))
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ClaimDue = %d jobs, %v; want 1", len(jobs), err)
	}
	return jobs[0]
}

func onlyDelivery(t *testing.T, st store.Store, eventID string) store.Delivery {
	t.Helper()
	ds, err := st.ListDeliveries(context.Background(), eventID)
	if err != nil || len(ds) != 1 {
		t.Fatalf("ListDeliveries = %d, %v; want 1", len(ds), err)
	}
	return ds[0]
}

func TestDeliverSendsSignedRequest(t *testing.T) {
	srv, requests := receiver(t, http.StatusNoContent)
	st, ep, ev := setup(t, srv.URL)
	w := NewWorker(st, Options{}, quietLogger())

	w.Deliver(context.Background(), claimOne(t, st, time.Now()))

	req := <-requests
	if string(req.body) != string(ev.Payload) {
		t.Errorf("body = %s, want %s", req.body, ev.Payload)
	}
	if got := req.header.Get("Hookrelay-Event-Id"); got != ev.ID {
		t.Errorf("Hookrelay-Event-Id = %q, want %q", got, ev.ID)
	}
	if err := signature.Verify(ep.Secret, req.header.Get(signature.Header), req.body, time.Minute, time.Now()); err != nil {
		t.Errorf("signature did not verify: %v", err)
	}

	d := onlyDelivery(t, st, ev.ID)
	if d.Status != store.StatusSucceeded || d.Attempts != 1 || d.LastStatusCode != http.StatusNoContent {
		t.Errorf("delivery = %+v, want succeeded after 1 attempt", d)
	}
}

func TestDeliverSchedulesRetryThenGivesUp(t *testing.T) {
	srv, _ := receiver(t, http.StatusServiceUnavailable)
	st, _, ev := setup(t, srv.URL)

	// A fake clock that starts just after the event was created.
	now := time.Now().Add(time.Second)
	w := NewWorker(st, Options{
		MaxAttempts: 2,
		Backoff:     Backoff{Base: 10 * time.Second, Max: time.Hour, Jitter: func() float64 { return 0 }},
	}, quietLogger())
	w.now = func() time.Time { return now }

	w.Deliver(context.Background(), claimOne(t, st, now))
	d := onlyDelivery(t, st, ev.ID)
	if d.Status != store.StatusPending || d.Attempts != 1 || d.LastStatusCode != 503 {
		t.Fatalf("after first failure: %+v", d)
	}
	if want := now.Add(5 * time.Second); !d.NextAttemptAt.Equal(want) {
		t.Errorf("retry scheduled for %v, want %v", d.NextAttemptAt, want)
	}

	now = now.Add(time.Minute)
	w.Deliver(context.Background(), claimOne(t, st, now))
	d = onlyDelivery(t, st, ev.ID)
	if d.Status != store.StatusFailed || d.Attempts != 2 || !strings.Contains(d.LastError, "503") {
		t.Errorf("after last attempt: %+v, want failed with a 503 error", d)
	}
}

func TestDeliverRecordsNetworkErrors(t *testing.T) {
	srv, _ := receiver(t, http.StatusOK)
	url := srv.URL
	srv.Close() // nothing is listening any more

	st, _, ev := setup(t, url)
	w := NewWorker(st, Options{}, quietLogger())
	w.Deliver(context.Background(), claimOne(t, st, time.Now()))

	d := onlyDelivery(t, st, ev.ID)
	if d.Status != store.StatusPending || d.LastStatusCode != 0 || d.LastError == "" {
		t.Errorf("delivery = %+v, want pending with a connection error", d)
	}
}

func TestDeliverDoesNotFollowRedirects(t *testing.T) {
	srv, _ := receiver(t, http.StatusFound)
	st, _, ev := setup(t, srv.URL)
	w := NewWorker(st, Options{}, quietLogger())
	w.Deliver(context.Background(), claimOne(t, st, time.Now()))

	if d := onlyDelivery(t, st, ev.ID); d.Status != store.StatusPending || d.LastStatusCode != http.StatusFound {
		t.Errorf("delivery = %+v, want a failed attempt with status 302", d)
	}
}

func TestRunDeliversAndStopsCleanly(t *testing.T) {
	srv, requests := receiver(t, http.StatusInternalServerError, http.StatusOK)
	st, _, ev := setup(t, srv.URL)
	w := NewWorker(st, Options{
		Concurrency:  2,
		PollInterval: 10 * time.Millisecond,
		Backoff:      Backoff{Base: 20 * time.Millisecond, Max: time.Second},
	}, quietLogger())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	w.Notify()

	deadline := time.After(5 * time.Second)
	for {
		d := onlyDelivery(t, st, ev.ID)
		if d.Status == store.StatusSucceeded {
			if d.Attempts != 2 {
				t.Errorf("succeeded after %d attempts, want 2", d.Attempts)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("delivery did not succeed in time: %+v", d)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if n := len(requests); n != 2 {
		t.Errorf("endpoint received %d requests, want 2", n)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}
