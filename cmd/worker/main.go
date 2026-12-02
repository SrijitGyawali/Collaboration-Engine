// Command worker consumes document events from Kafka (KAFKA_BROKERS) as the
// consumer group "snapshot-worker" and saves a snapshot of each document
// every SNAPSHOT_EVERY operations (default 100) to PostgreSQL (DATABASE_URL),
// so the sync service can load documents without replaying their whole
// history. Kafka delivers at least once; handling an event twice is harmless.
//
// It serves GET /healthz over HTTP (WORKER_HTTP_ADDR, default :8083).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/events"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/platform"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
)

func main() {
	platform.Main("worker", func(ctx context.Context, log *slog.Logger) error {
		url := platform.Env("DATABASE_URL", "")
		if url == "" {
			return errors.New("DATABASE_URL is not set")
		}
		every, err := strconv.ParseInt(platform.Env("SNAPSHOT_EVERY", "100"), 10, 64)
		if err != nil || every <= 0 {
			return errors.New("SNAPSHOT_EVERY must be a positive number")
		}
		st, err := store.Open(ctx, url)
		if err != nil {
			return err
		}
		defer st.Close()

		brokers := platform.List(platform.Env("KAFKA_BROKERS", "localhost:19092"))
		snaps := events.NewSnapshotter(st, log, every)
		consumer, err := events.NewConsumer(ctx, brokers, "snapshot-worker", store.TopicDocEvents, snaps, log)
		if err != nil {
			return err
		}
		defer consumer.Close()
		log.Info("snapshotting documents", "brokers", brokers, "every", every)

		// The consumer stops before it leaves the group and the store closes.
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			consumer.Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()

		mux := http.NewServeMux()
		platform.RegisterHealth(mux)
		return platform.ServeHTTP(ctx, log, platform.Env("WORKER_HTTP_ADDR", ":8083"), mux)
	})
}
