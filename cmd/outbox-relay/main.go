// Command outbox-relay reads unpublished rows from the outbox table
// (DATABASE_URL) and publishes them to Kafka (KAFKA_BROKERS), marking each
// row once the broker has accepted it. Run one at a time.
//
// It serves GET /healthz over HTTP (RELAY_HTTP_ADDR, default :8082).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/events"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/platform"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
)

// partitions of the events topic: the most consumers that can share it.
const partitions = 6

func main() {
	platform.Main("outbox-relay", func(ctx context.Context, log *slog.Logger) error {
		url := platform.Env("DATABASE_URL", "")
		if url == "" {
			return errors.New("DATABASE_URL is not set")
		}
		st, err := store.Open(ctx, url)
		if err != nil {
			return err
		}
		defer st.Close()

		brokers := strings.Split(platform.Env("KAFKA_BROKERS", "localhost:19092"), ",")
		producer, err := events.NewProducer(ctx, brokers)
		if err != nil {
			return err
		}
		defer producer.Close()
		if err := producer.EnsureTopic(ctx, store.TopicDocEvents, partitions); err != nil {
			return err
		}
		log.Info("relaying the outbox to Kafka", "brokers", brokers, "topic", store.TopicDocEvents)

		// The relay ends before the producer and the store are closed.
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			events.NewRelay(st, producer, log, events.RelayOptions{}).Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()

		mux := http.NewServeMux()
		platform.RegisterHealth(mux)
		return platform.ServeHTTP(ctx, log, platform.Env("RELAY_HTTP_ADDR", ":8082"), mux)
	})
}
