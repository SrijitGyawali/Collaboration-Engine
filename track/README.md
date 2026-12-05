# Daily progress log

One file per working day: what was planned, what got built, what was learned, and what comes next. The full plan runs from Nov 1 to Nov 30, 2026.

| Day | Date | Focus | Log |
| --- | --- | --- | --- |
| 0 | Oct 31 | Repository setup and tooling | [2026-10-31](2026-10-31.md) |
| 1 | Nov 1 | CRDT IDs, Lamport clock, operations, inserts | [2026-11-01](2026-11-01.md) |
| 2 | Nov 2 | Concurrent insert ordering, tombstone deletes | [2026-11-02](2026-11-02.md) |
| 3 | Nov 3 | Idempotent re-delivery, pending buffer for early ops | [2026-11-03](2026-11-03.md) |
| 4 | Nov 4 (done Nov 5) | Invariants, property tests, fuzzing | [2026-11-04](2026-11-04.md) |
| 5 | Nov 5 | Flat document order, position API, benchmarks | [2026-11-05](2026-11-05.md) |
| 6 | Nov 6 | WebAssembly bridge, Next.js app, CRDT in the browser | [2026-11-06](2026-11-06.md) |
| 7 | Nov 7 | Editor binding, tab-to-tab sync, IME support | [2026-11-07](2026-11-07.md) |
| 8 | Nov 8 (finished Nov 9) | PostgreSQL data layer, transactional outbox | [2026-11-08](2026-11-08.md) |
| 9 | Nov 9 | Sync service actors, WebSocket gateway | [2026-11-09](2026-11-09.md) |
| 10 | Nov 10 | PostgreSQL persistence, catch-up from lastSeq, guest identity | [2026-11-10](2026-11-10.md) |
| 11 | Nov 11 | Browser editing through the gateway, unacked queue | [2026-11-11](2026-11-11.md) |
| 12 | Nov 12 | gRPC contract, generated code, sync service over gRPC | [2026-11-12](2026-11-12.md) |
| 13 | Nov 13 | Gateway over gRPC, Docker images, full stack in Compose | [2026-11-13](2026-11-13.md) |
| 14 | Nov 14 | CI fixed, integration tests through every layer, keepalive pings | [2026-11-14](2026-11-14.md) |
| 15 | Nov 15 | Redis Pub/Sub: the sync service publishes, gateways subscribe per document | [2026-11-15](2026-11-15.md) |
| 16 | Nov 16 | Two gateways behind a Caddy proxy, cross-gateway tests in Go and the browser | [2026-11-16](2026-11-16.md) |
| 17 | Nov 17 | Presence with a TTL and heartbeat, live cursors in the editor | [2026-11-17](2026-11-17.md) |
| 19 | Nov 19 | Small day: peer count in the editor | [2026-11-19](2026-11-19.md) |
| 21 | Nov 21 | Offline editing | [2026-11-21](2026-11-21.md) |
| 22 | Nov 22 | Gap recovery | [2026-11-22](2026-11-22.md) |
| 23 | Nov 23 | Failure tests | [2026-11-23](2026-11-23.md) |
| 24 | Nov 24 | Outbox relay | [2026-11-24](2026-11-24.md) |
| 31 | Dec 1 | CRDT snapshots (Snapshot, Restore), fuzz-tested | [2026-12-01](2026-12-01.md) |
| 32 | Dec 2 | Snapshot worker: Kafka consumer group | [2026-12-02](2026-12-02.md) |
| 35 | Dec 5 | The sync service loads from snapshots | [2026-12-05](2026-12-05.md) |

## Weekly goals

| Week | Dates | Goal |
| --- | --- | --- |
| 1 | Nov 1 to 7 | CRDT core with property tests; WebAssembly build; editor skeleton |
| 2 | Nov 8 to 14 | PostgreSQL, WebSocket server, split into services over gRPC |
| 3 | Nov 15 to 21 | Redis fan-out, presence, offline editing, failure tests |
| 4 | Nov 22 to 30 | Outbox and Kafka workers, metrics, load test, demo |
