package store

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"
)

// Memory is an in-memory Store. It is safe for concurrent use and follows
// the same semantics as Postgres, but loses all data when the process exits.
type Memory struct {
	mu         sync.Mutex
	endpoints  map[string]Endpoint
	events     map[string]Event
	deliveries map[string]Delivery
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{
		endpoints:  make(map[string]Endpoint),
		events:     make(map[string]Event),
		deliveries: make(map[string]Delivery),
	}
}

var _ Store = (*Memory)(nil)

func (m *Memory) CreateEndpoint(_ context.Context, ep Endpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ep.EventTypes = slices.Clone(ep.EventTypes)
	m.endpoints[ep.ID] = ep
	return nil
}

func (m *Memory) GetEndpoint(_ context.Context, id string) (Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ep, ok := m.endpoints[id]
	if !ok {
		return Endpoint{}, ErrNotFound
	}
	return ep, nil
}

func (m *Memory) ListEndpoints(_ context.Context) ([]Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	eps := make([]Endpoint, 0, len(m.endpoints))
	for _, ep := range m.endpoints {
		eps = append(eps, ep)
	}
	slices.SortFunc(eps, func(a, b Endpoint) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return eps, nil
}

func (m *Memory) DeleteEndpoint(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.endpoints[id]; !ok {
		return ErrNotFound
	}
	delete(m.endpoints, id)
	for dID, d := range m.deliveries {
		if d.EndpointID == id {
			delete(m.deliveries, dID)
		}
	}
	return nil
}

func (m *Memory) CreateEvent(_ context.Context, ev Event) ([]Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ev.Payload = slices.Clone(ev.Payload)
	m.events[ev.ID] = ev

	eps := make([]Endpoint, 0, len(m.endpoints))
	for _, ep := range m.endpoints {
		if ep.Matches(ev.Type) {
			eps = append(eps, ep)
		}
	}
	slices.SortFunc(eps, func(a, b Endpoint) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})

	out := make([]Delivery, 0, len(eps))
	for _, ep := range eps {
		d := Delivery{
			ID:            NewID("dlv"),
			EventID:       ev.ID,
			EndpointID:    ep.ID,
			Status:        StatusPending,
			NextAttemptAt: ev.CreatedAt,
			CreatedAt:     ev.CreatedAt,
			UpdatedAt:     ev.CreatedAt,
		}
		m.deliveries[d.ID] = d
		out = append(out, d)
	}
	return out, nil
}

func (m *Memory) GetEvent(_ context.Context, id string) (Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ev, ok := m.events[id]
	if !ok {
		return Event{}, ErrNotFound
	}
	return ev, nil
}

func (m *Memory) ListEvents(_ context.Context, limit int) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	evs := make([]Event, 0, len(m.events))
	for _, ev := range m.events {
		evs = append(evs, ev)
	}
	slices.SortFunc(evs, func(a, b Event) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	if len(evs) > limit {
		evs = evs[:limit]
	}
	return evs, nil
}

func (m *Memory) ListDeliveries(_ context.Context, eventIDs ...string) ([]Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Delivery
	for _, d := range m.deliveries {
		if slices.Contains(eventIDs, d.EventID) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Delivery) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

func (m *Memory) ClaimDue(_ context.Context, now time.Time, limit int, leaseUntil time.Time) ([]Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var due []Delivery
	for _, d := range m.deliveries {
		if d.Status == StatusPending && !d.NextAttemptAt.After(now) {
			due = append(due, d)
		}
	}
	slices.SortFunc(due, func(a, b Delivery) int {
		return cmp.Or(a.NextAttemptAt.Compare(b.NextAttemptAt), cmp.Compare(a.ID, b.ID))
	})
	if len(due) > limit {
		due = due[:limit]
	}

	jobs := make([]Job, 0, len(due))
	for _, d := range due {
		ep, epOK := m.endpoints[d.EndpointID]
		ev, evOK := m.events[d.EventID]
		if !epOK || !evOK {
			continue
		}
		d.NextAttemptAt = leaseUntil
		d.UpdatedAt = now
		m.deliveries[d.ID] = d
		jobs = append(jobs, Job{
			DeliveryID:  d.ID,
			EventID:     ev.ID,
			EventType:   ev.Type,
			Payload:     slices.Clone(ev.Payload),
			EndpointID:  ep.ID,
			EndpointURL: ep.URL,
			Secret:      ep.Secret,
			Attempts:    d.Attempts,
		})
	}
	return jobs, nil
}

func (m *Memory) RecordAttempt(_ context.Context, res AttemptResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.deliveries[res.DeliveryID]
	if !ok {
		return ErrNotFound
	}
	d.Status = res.Status
	d.Attempts++
	d.LastStatusCode = res.StatusCode
	d.LastError = res.Error
	d.NextAttemptAt = res.NextAttemptAt
	d.UpdatedAt = res.At
	m.deliveries[d.ID] = d
	return nil
}

func (m *Memory) Stats(_ context.Context) (Stats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Stats{Endpoints: len(m.endpoints), Events: len(m.events)}
	for _, d := range m.deliveries {
		switch d.Status {
		case StatusPending:
			s.Pending++
		case StatusSucceeded:
			s.Succeeded++
		case StatusFailed:
			s.Failed++
		}
	}
	return s, nil
}
