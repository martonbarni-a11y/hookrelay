package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/martonbarni-a11y/hookrelay/internal/store"
)

type createEndpointRequest struct {
	URL        string   `json:"url"`
	EventTypes []string `json:"event_types"`
	// Secret is optional; one is generated when it is empty.
	Secret string `json:"secret"`
}

func (s *server) createEndpoint(w http.ResponseWriter, r *http.Request) error {
	var req createEndpointRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if err := validateURL(req.URL); err != nil {
		return err
	}
	for _, t := range req.EventTypes {
		if t == "*" {
			continue
		}
		if err := validateEventType(t); err != nil {
			return err
		}
	}

	secret := req.Secret
	switch {
	case secret == "":
		secret = store.NewID("whsec")
	case len(secret) < 16:
		return badRequest("secret must be at least 16 characters")
	}

	types := req.EventTypes
	if types == nil {
		types = []string{}
	}
	ep := store.Endpoint{
		ID:         store.NewID("ep"),
		URL:        req.URL,
		EventTypes: types,
		Secret:     secret,
		CreatedAt:  s.now().UTC(),
	}
	if err := s.store.CreateEndpoint(r.Context(), ep); err != nil {
		return err
	}
	// The only response that includes the secret.
	writeJSON(w, http.StatusCreated, ep)
	return nil
}

func (s *server) listEndpoints(w http.ResponseWriter, r *http.Request) error {
	eps, err := s.store.ListEndpoints(r.Context())
	if err != nil {
		return err
	}
	for i := range eps {
		eps[i].Secret = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": eps})
	return nil
}

func (s *server) getEndpoint(w http.ResponseWriter, r *http.Request) error {
	ep, err := s.store.GetEndpoint(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	ep.Secret = ""
	writeJSON(w, http.StatusOK, ep)
	return nil
}

func (s *server) deleteEndpoint(w http.ResponseWriter, r *http.Request) error {
	if err := s.store.DeleteEndpoint(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type publishEventRequest struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type eventResponse struct {
	store.Event
	Deliveries []store.Delivery `json:"deliveries"`
}

func (s *server) publishEvent(w http.ResponseWriter, r *http.Request) error {
	var req publishEventRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if err := validateEventType(req.Type); err != nil {
		return err
	}
	if len(req.Payload) == 0 || string(req.Payload) == "null" {
		return badRequest("payload is required")
	}

	ev := store.Event{
		ID:        store.NewID("evt"),
		Type:      req.Type,
		Payload:   req.Payload,
		CreatedAt: s.now().UTC(),
	}
	deliveries, err := s.store.CreateEvent(r.Context(), ev)
	if err != nil {
		return err
	}
	s.notify()

	// 202: the event is stored and deliveries are queued, not yet sent.
	writeJSON(w, http.StatusAccepted, eventResponse{Event: ev, Deliveries: nonNil(deliveries)})
	return nil
}

func (s *server) listEvents(w http.ResponseWriter, r *http.Request) error {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return badRequest("limit must be a number from 1 to 100")
		}
		limit = n
	}

	events, err := s.store.ListEvents(r.Context(), limit)
	if err != nil {
		return err
	}
	ids := make([]string, len(events))
	for i, ev := range events {
		ids[i] = ev.ID
	}
	deliveries, err := s.store.ListDeliveries(r.Context(), ids...)
	if err != nil {
		return err
	}
	byEvent := make(map[string][]store.Delivery, len(events))
	for _, d := range deliveries {
		byEvent[d.EventID] = append(byEvent[d.EventID], d)
	}

	out := make([]eventResponse, len(events))
	for i, ev := range events {
		out[i] = eventResponse{Event: ev, Deliveries: nonNil(byEvent[ev.ID])}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
	return nil
}

func (s *server) getEvent(w http.ResponseWriter, r *http.Request) error {
	ev, err := s.store.GetEvent(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	deliveries, err := s.store.ListDeliveries(r.Context(), ev.ID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, eventResponse{Event: ev, Deliveries: nonNil(deliveries)})
	return nil
}

func (s *server) stats(w http.ResponseWriter, r *http.Request) error {
	st, err := s.store.Stats(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

func validateURL(raw string) error {
	if raw == "" {
		return badRequest("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return badRequest("url must be an absolute http or https URL")
	}
	return nil
}

// validateEventType accepts names like "order.paid" or "user_signup-v2".
func validateEventType(t string) error {
	if t == "" || len(t) > 100 {
		return badRequest("event type must be 1 to 100 characters")
	}
	for _, c := range t {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			return badRequest("event type may only contain letters, digits, '.', '_' and '-'")
		}
	}
	return nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
