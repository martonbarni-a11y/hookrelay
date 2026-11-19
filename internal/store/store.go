// Package store defines hookrelay's data model and the Store interface,
// with a PostgreSQL implementation for production and an in-memory one for
// local development and tests.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = errors.New("not found")

// DeliveryStatus is the lifecycle state of a single delivery.
type DeliveryStatus string

const (
	// StatusPending deliveries are waiting for their first or next attempt.
	StatusPending DeliveryStatus = "pending"
	// StatusSucceeded deliveries received a 2xx response.
	StatusSucceeded DeliveryStatus = "succeeded"
	// StatusFailed deliveries used up every attempt without a 2xx response.
	StatusFailed DeliveryStatus = "failed"
)

// Endpoint is a subscriber URL that receives events.
type Endpoint struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// EventTypes lists the event types this endpoint receives. An empty list
	// or "*" means every type.
	EventTypes []string `json:"event_types"`
	// Secret signs requests to this endpoint. The API only returns it once,
	// when the endpoint is created.
	Secret    string    `json:"secret,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Matches reports whether the endpoint subscribes to eventType.
func (e Endpoint) Matches(eventType string) bool {
	if len(e.EventTypes) == 0 {
		return true
	}
	return slices.Contains(e.EventTypes, "*") || slices.Contains(e.EventTypes, eventType)
}

// Event is something that happened in the producer's system.
type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// Delivery tracks sending one event to one endpoint.
type Delivery struct {
	ID             string         `json:"id"`
	EventID        string         `json:"event_id"`
	EndpointID     string         `json:"endpoint_id"`
	Status         DeliveryStatus `json:"status"`
	Attempts       int            `json:"attempts"`
	NextAttemptAt  time.Time      `json:"next_attempt_at"`
	LastStatusCode int            `json:"last_status_code,omitempty"`
	LastError      string         `json:"last_error,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

// Job is a claimed delivery together with everything needed to send it.
type Job struct {
	DeliveryID  string
	EventID     string
	EventType   string
	Payload     json.RawMessage
	EndpointID  string
	EndpointURL string
	Secret      string
	// Attempts is the number of attempts made before this one.
	Attempts int
}

// AttemptResult is the outcome of one delivery attempt.
type AttemptResult struct {
	DeliveryID string
	Status     DeliveryStatus
	StatusCode int
	Error      string
	// NextAttemptAt is when a pending delivery becomes due again. It is
	// ignored by workers for succeeded and failed deliveries.
	NextAttemptAt time.Time
	At            time.Time
}

// Stats are aggregate counts shown on the dashboard.
type Stats struct {
	Endpoints int `json:"endpoints"`
	Events    int `json:"events"`
	Pending   int `json:"pending"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// Store persists endpoints, events and deliveries, and acts as the work
// queue for delivery workers.
type Store interface {
	CreateEndpoint(ctx context.Context, ep Endpoint) error
	GetEndpoint(ctx context.Context, id string) (Endpoint, error)
	ListEndpoints(ctx context.Context) ([]Endpoint, error)
	// DeleteEndpoint removes the endpoint and all of its deliveries.
	DeleteEndpoint(ctx context.Context, id string) error

	// CreateEvent stores ev and, in the same transaction, one pending
	// delivery for every endpoint subscribed to its type.
	CreateEvent(ctx context.Context, ev Event) ([]Delivery, error)
	GetEvent(ctx context.Context, id string) (Event, error)
	// ListEvents returns the newest events first.
	ListEvents(ctx context.Context, limit int) ([]Event, error)
	ListDeliveries(ctx context.Context, eventIDs ...string) ([]Delivery, error)

	// ClaimDue leases up to limit pending deliveries that are due at now.
	// A claimed delivery is not returned again until leaseUntil, so if the
	// worker holding it crashes, another worker retries it after the lease.
	ClaimDue(ctx context.Context, now time.Time, limit int, leaseUntil time.Time) ([]Job, error)
	// RecordAttempt stores the outcome of an attempt and increments the
	// attempt count.
	RecordAttempt(ctx context.Context, res AttemptResult) error

	Stats(ctx context.Context) (Stats, error)
}

// NewID returns a random identifier such as "evt_1f0c9b2e4a7d3c5b8e6f0a12".
func NewID(prefix string) string {
	b := make([]byte, 12)
	// crypto/rand.Read only fails if the OS random source is unavailable,
	// in which case nothing secure can continue.
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b)
}
