// Command receiver is an example webhook consumer. It verifies hookrelay's
// signature on every request and can fail on purpose so you can watch
// retries happen.
//
//	RECEIVER_SECRET=whsec_demo_change_me RECEIVER_FAIL_RATE=0.3 go run ./cmd/receiver
package main

import (
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/martonbarni-a11y/hookrelay/internal/signature"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	addr := os.Getenv("RECEIVER_ADDR")
	if addr == "" {
		addr = ":9000"
	}
	secret := os.Getenv("RECEIVER_SECRET")
	if secret == "" {
		log.Error("RECEIVER_SECRET is required: use the secret you registered the endpoint with")
		os.Exit(1)
	}
	failRate, _ := strconv.ParseFloat(os.Getenv("RECEIVER_FAIL_RATE"), 64)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "could not read body", http.StatusBadRequest)
			return
		}

		// Always verify before trusting anything in the request.
		if err := signature.Verify(secret, r.Header.Get(signature.Header), body, 5*time.Minute, time.Now()); err != nil {
			log.Warn("rejected request", "err", err)
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		eventID := r.Header.Get("Hookrelay-Event-Id")
		if rand.Float64() < failRate {
			log.Info("simulating an outage", "event_id", eventID)
			http.Error(w, "simulated outage", http.StatusServiceUnavailable)
			return
		}

		// A real consumer would record eventID and skip duplicates, since
		// delivery is at-least-once.
		log.Info("received event",
			"event_id", eventID,
			"type", r.Header.Get("Hookrelay-Event-Type"),
			"body", string(body),
		)
		w.WriteHeader(http.StatusNoContent)
	})

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Info("receiver listening", "addr", addr, "fail_rate", failRate)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("receiver stopped", "err", err)
		os.Exit(1)
	}
}
