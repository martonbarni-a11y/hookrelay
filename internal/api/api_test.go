package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/martonbarni-a11y/hookrelay/internal/store"
)

const testKey = "test-api-key"

type testServer struct {
	t        *testing.T
	handler  http.Handler
	notified int
}

func newTestServer(t *testing.T) *testServer {
	ts := &testServer{t: t}
	ts.handler = New(Options{
		Store:  store.NewMemory(),
		APIKey: testKey,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Notify: func() { ts.notified++ },
	})
	return ts
}

func (ts *testServer) do(method, path, body string) *httptest.ResponseRecorder {
	ts.t.Helper()
	return ts.doWithKey(method, path, body, testKey)
}

func (ts *testServer) doWithKey(method, path, body, key string) *httptest.ResponseRecorder {
	ts.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return v
}

func expectStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, want, rec.Body.String())
	}
}

func TestHealthzNeedsNoKey(t *testing.T) {
	ts := newTestServer(t)
	expectStatus(t, ts.doWithKey("GET", "/healthz", "", ""), http.StatusOK)
}

func TestAPIRequiresKey(t *testing.T) {
	ts := newTestServer(t)
	expectStatus(t, ts.doWithKey("GET", "/v1/endpoints", "", ""), http.StatusUnauthorized)
	expectStatus(t, ts.doWithKey("GET", "/v1/endpoints", "", "wrong-key"), http.StatusUnauthorized)
	expectStatus(t, ts.do("GET", "/v1/endpoints", ""), http.StatusOK)
}

func TestCreateEndpointValidation(t *testing.T) {
	ts := newTestServer(t)
	tests := map[string]string{
		"missing url":     `{}`,
		"relative url":    `{"url":"/hooks"}`,
		"ftp url":         `{"url":"ftp://example.com/hooks"}`,
		"bad event type":  `{"url":"https://example.com","event_types":["order paid"]}`,
		"short secret":    `{"url":"https://example.com","secret":"short"}`,
		"unknown field":   `{"url":"https://example.com","retries":3}`,
		"not json":        `url=https://example.com`,
		"wrong json type": `{"url":42}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			expectStatus(t, ts.do("POST", "/v1/endpoints", body), http.StatusBadRequest)
		})
	}
}

func TestEndpointLifecycle(t *testing.T) {
	ts := newTestServer(t)

	rec := ts.do("POST", "/v1/endpoints", `{"url":"https://example.com/hooks","event_types":["order.paid"]}`)
	expectStatus(t, rec, http.StatusCreated)
	created := decode[store.Endpoint](t, rec)
	if !strings.HasPrefix(created.Secret, "whsec_") {
		t.Errorf("created endpoint secret = %q, want a generated whsec_ secret", created.Secret)
	}

	rec = ts.do("GET", "/v1/endpoints", "")
	expectStatus(t, rec, http.StatusOK)
	list := decode[struct{ Data []store.Endpoint }](t, rec)
	if len(list.Data) != 1 || list.Data[0].ID != created.ID {
		t.Fatalf("list = %+v, want the created endpoint", list.Data)
	}
	if list.Data[0].Secret != "" {
		t.Error("list response leaked the endpoint secret")
	}

	rec = ts.do("GET", "/v1/endpoints/"+created.ID, "")
	expectStatus(t, rec, http.StatusOK)
	if decode[store.Endpoint](t, rec).Secret != "" {
		t.Error("get response leaked the endpoint secret")
	}

	expectStatus(t, ts.do("DELETE", "/v1/endpoints/"+created.ID, ""), http.StatusNoContent)
	expectStatus(t, ts.do("GET", "/v1/endpoints/"+created.ID, ""), http.StatusNotFound)
	expectStatus(t, ts.do("DELETE", "/v1/endpoints/"+created.ID, ""), http.StatusNotFound)
}

func TestPublishEventFansOut(t *testing.T) {
	ts := newTestServer(t)
	expectStatus(t, ts.do("POST", "/v1/endpoints", `{"url":"https://a.example.com","event_types":["order.paid"]}`), http.StatusCreated)
	expectStatus(t, ts.do("POST", "/v1/endpoints", `{"url":"https://b.example.com","event_types":["user.created"]}`), http.StatusCreated)

	rec := ts.do("POST", "/v1/events", `{"type":"order.paid","payload":{"order_id":42}}`)
	expectStatus(t, rec, http.StatusAccepted)
	published := decode[eventResponse](t, rec)
	if len(published.Deliveries) != 1 {
		t.Fatalf("event fanned out to %d endpoints, want 1", len(published.Deliveries))
	}
	if ts.notified != 1 {
		t.Errorf("worker notified %d times, want 1", ts.notified)
	}

	rec = ts.do("GET", "/v1/events/"+published.ID, "")
	expectStatus(t, rec, http.StatusOK)
	if got := decode[eventResponse](t, rec); got.Type != "order.paid" || len(got.Deliveries) != 1 {
		t.Errorf("get event = %+v", got)
	}

	rec = ts.do("GET", "/v1/events?limit=5", "")
	expectStatus(t, rec, http.StatusOK)
	if list := decode[struct{ Data []eventResponse }](t, rec); len(list.Data) != 1 || len(list.Data[0].Deliveries) != 1 {
		t.Errorf("list events = %+v", list.Data)
	}

	rec = ts.do("GET", "/v1/stats", "")
	expectStatus(t, rec, http.StatusOK)
	if got := decode[store.Stats](t, rec); got != (store.Stats{Endpoints: 2, Events: 1, Pending: 1}) {
		t.Errorf("stats = %+v", got)
	}
}

func TestPublishEventValidation(t *testing.T) {
	ts := newTestServer(t)
	for name, body := range map[string]string{
		"missing type":    `{"payload":{}}`,
		"missing payload": `{"type":"order.paid"}`,
		"null payload":    `{"type":"order.paid","payload":null}`,
		"bad type":        `{"type":"order/paid","payload":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			expectStatus(t, ts.do("POST", "/v1/events", body), http.StatusBadRequest)
		})
	}
	expectStatus(t, ts.do("GET", "/v1/events?limit=1000", ""), http.StatusBadRequest)
	expectStatus(t, ts.do("GET", "/v1/events/evt_missing", ""), http.StatusNotFound)
}

func TestRejectsLargeBodies(t *testing.T) {
	ts := newTestServer(t)
	big := `{"type":"order.paid","payload":"` + strings.Repeat("x", maxBodyBytes) + `"}`
	expectStatus(t, ts.do("POST", "/v1/events", big), http.StatusRequestEntityTooLarge)
}
