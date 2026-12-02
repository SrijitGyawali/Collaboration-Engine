// Package events is the Kafka side of the background path: the producer, the
// relay that moves committed operations from the outbox table to Kafka, and
// the consumer and snapshotter that read them back.
// Messages are keyed by document ID so one document's events stay in order
// on a single partition.
package events
