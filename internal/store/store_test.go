package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/martonbarni-a11y/hookrelay/internal/store"
	"github.com/martonbarni-a11y/hookrelay/internal/store/storetest"
)

func TestMemory(t *testing.T) {
	storetest.Run(t, func(*testing.T) store.Store { return store.NewMemory() })
}

// TestPostgres runs the same suite against a real database. CI sets
// HOOKRELAY_TEST_DATABASE_URL; locally, start one with `docker compose up db`.
func TestPostgres(t *testing.T) {
	url := os.Getenv("HOOKRELAY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set HOOKRELAY_TEST_DATABASE_URL to run the PostgreSQL tests")
	}
	ctx := context.Background()
	pg, err := store.NewPostgres(ctx, url)
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(pg.Close)

	storetest.Run(t, func(t *testing.T) store.Store {
		if err := pg.TruncateForTest(ctx); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		return pg
	})
}
