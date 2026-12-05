# Collab Engine

[![CI](https://github.com/SrijitGyawali/Collaboration-Engine/actions/workflows/ci.yml/badge.svg)](https://github.com/SrijitGyawali/Collaboration-Engine/actions/workflows/ci.yml)

A distributed real-time collaborative text editor written in Go. Several people edit the same document at once, including while offline, and every copy converges to the same text.

The core is a custom sequence CRDT. Around it, Go services communicate over gRPC, PostgreSQL is the source of truth, Redis fans live edits out across gateway replicas, and Kafka feeds background workers through a transactional outbox.

> **Status:** in active development, November 2026. The table under [Roadmap](#roadmap) shows what works today. Nothing below is claimed until it is built and tested.

## Why this project

Most collaborative-editor demos use a ready-made library such as Yjs. This one implements the merge algorithm itself and proves it with tests:

- concurrent inserts at the same position resolve the same way on every replica
- operations delivered out of order, twice, or after a reconnect still converge
- an acknowledged edit is never lost, even if a gateway crashes

The CRDT's guarantees and API are documented in [internal/crdt](internal/crdt/doc.go), with runnable examples in [example_test.go](internal/crdt/example_test.go). It is tested four ways:

- **Example tests** for specific cases, such as the classic same-position conflict.
- **Property tests:** hundreds of random sessions with 3 to 5 replicas on a network that delays, reorders and repeats messages, checked for convergence, for edits landing where they were made, and against an independent reference model.
- **Fuzz tests** (Go's built-in fuzzer) for malformed operations, fuzzer-chosen editing histories and position edits. These also run in CI on every push.
- **Integration tests** run the services as they are deployed: WebSocket clients, gateways, real gRPC, the sync service, PostgreSQL and Redis. They cover several people editing at once (on one gateway, and spread over two through Redis), reconnecting after a dropped connection, pub/sub losing messages, a gateway shut down or killed mid-edit, and the sync service restarting mid-edit or crashing between storing an edit and acknowledging it.

## Architecture

```mermaid
flowchart TB
    B["Browser clients<br/>Next.js · CRDT (WebAssembly) · IndexedDB"]
    G1["Gateway 1<br/>WebSocket, stateless"]
    G2["Gateway 2<br/>WebSocket, stateless"]
    S["Sync Service<br/>CRDT actor per document"]
    R[("Redis<br/>Pub/Sub · presence")]
    P[("PostgreSQL<br/>operations · snapshots · outbox")]
    O["Outbox relay"]
    K[("Kafka / Redpanda")]
    W["Workers<br/>snapshots · history"]

    B <-->|WebSocket| G1
    B <-->|WebSocket| G2
    G1 -->|gRPC| S
    G2 -->|gRPC| S
    S -->|op + outbox, one transaction| P
    S -->|publish| R
    R -->|fan-out| G1
    R -->|fan-out| G2
    P --> O --> K --> W
    W -->|snapshots| P
```

**How one edit flows through the system:**

1. The browser applies the edit to its local CRDT immediately and sends it over WebSocket.
2. The gateway forwards it to the sync service with `ApplyOperations` (gRPC).
3. The sync service drops duplicates by `op_id` and applies the edit to that document's CRDT.
4. In one PostgreSQL transaction, it stores the operation with a per-document `seq` and writes an outbox row.
5. The client receives `ack {op_id, seq}` only after that commit.
6. The operation is published to Redis, and every gateway forwards it to its clients.
7. The outbox relay publishes the event to Kafka, where workers build snapshots and history.

Redis Pub/Sub is fast but can lose messages, for example while Redis restarts. PostgreSQL has every operation, so a client that missed some fetches them by `seq`.

**What runs today:** steps 1 to 6 work end to end, with two gateways behind a proxy in the Compose stack. Every edit also writes its outbox row, and the relay publishes those to Kafka, keyed by document. The snapshot worker reads them and saves a snapshot of each document every 100 operations, and the sync service loads a document from its newest snapshot, replaying only what came after (about 4.5 times faster than replaying everything, for a 20,000-character document). The history worker is not built yet. A client that misses a Redis message sees the jump in `seq`, waits a second in case the message is only late, and asks its gateway for what is missing; it also checks every 30 seconds, since losing the very last message leaves no jump.

```text
                         ┌─▶ gateway A ─┐
browser ──▶ proxy (Caddy)┤              ├──gRPC──▶ sync service ──▶ PostgreSQL (operations + outbox)
 (CRDT in WebAssembly)   └─▶ gateway B ─┘        (CRDT actor per document)
                               ▲     ▲                   │
                               └─────┴──── Redis ◀───────┘ publish committed ops
```

Each gateway subscribes to a document's Redis channel while any of its clients has the document open, and forwards each edit to everyone except its author, who already has an ack.

**Presence:** each gateway keeps its editors in a Redis hash per document (`collab:doc:<id>:presence`), one field per editor with its own 30 s TTL, and refreshes them every 10 s (a heartbeat). Joins, cursor moves and departures travel on the same channel as edits. An editor whose gateway crashes never says goodbye: its entry expires, and browsers drop a peer they have not heard from in 30 s.

## Tech stack

| Component | Responsibility |
| --- | --- |
| Go | All backend services; one goroutine per connection and per active document |
| Sequence CRDT (RGA-style) | Deterministic merge of concurrent and offline edits |
| WebSocket | Two-way, low-latency link between browser and gateway |
| gRPC + Protocol Buffers | Typed contracts between gateway and sync service |
| PostgreSQL | Durable operations log, snapshots and transactional outbox |
| Redis | Live fan-out across gateways (Pub/Sub) and presence with TTL |
| Kafka (Redpanda locally) | Durable, replayable event stream for background workers |
| Next.js + TypeScript | Editor UI; runs the Go CRDT compiled to WebAssembly |
| Docker Compose | Reproducible local environment |

## Repository layout

```text
cmd/
  gateway/        WebSocket server; sends every edit to sync over gRPC, hears edits back through Redis
  sync/           gRPC server around the sync service; PostgreSQL writes, Redis publishes
  outbox-relay/   Publishes outbox rows to Kafka
  worker/         Kafka consumer group: a snapshot every 100 operations
  crdt-wasm/      Exposes internal/crdt to the browser as WebAssembly
internal/
  crdt/           The CRDT library (standard library only)
  wire/           JSON / JavaScript form of CRDT ops
  store/          PostgreSQL repositories; memstore (in memory) and storetest (test database)
  pubsub/         Redis Pub/Sub fan-out (and an in-memory broker for tests)
  presence/       Who has each document open, in Redis entries with a TTL
  events/         Kafka producer and consumers
  gateway/        WebSocket protocol and rooms
  syncsvc/        Sync service: one CRDT actor per document
  syncrpc/        gRPC server and client for the sync service
  platform/       Config, logging, graceful shutdown
proto/            gRPC contract (buf)
gen/              Go code generated from proto/ (make proto)
migrations/       PostgreSQL schema (golang-migrate)
deploy/           Docker Compose: infrastructure, the services, two gateways behind Caddy
web/              Next.js + TypeScript frontend; runs the Go CRDT as WebAssembly
track/            Daily progress log
```

## Getting started

**Prerequisites:** Go 1.26+, Docker, Make, and Node.js 24+ for the frontend. Code generation tools are pinned and run through Go; nothing else to install.

```bash
git clone https://github.com/SrijitGyawali/Collaboration-Engine.git
cd Collaboration-Engine
cp .env.example .env
make up      # Postgres (15432), Redis (16379), Redpanda (19092) + migrations
make test
make build
```

To run the web app (it loads the Go CRDT as WebAssembly):

```bash
make web-install
make web-dev   # http://localhost:3000
```

Then open http://localhost:3000/editor in two tabs and type in both: edits merge through the CRDT, between tabs of one browser.

### Run the whole system

```bash
make stack                              # infrastructure, migrations, sync service, two gateways, proxy
cp web/.env.example web/.env.local      # point the editor at ws://localhost:8080/ws (the proxy)
make web-dev
```

Open http://localhost:3000/editor in two different browsers. The proxy sends each connection to the gateway with fewer open connections, so two editors usually end up on different gateways and see each other's edits through Redis. If a gateway is stopped (`docker stop collab-engine-gateway-b-1`), its editors reconnect through the proxy to the other one and keep all their edits.

The editor saves the document in the browser (IndexedDB). It opens from that copy at once, and edits made offline survive a reload and are delivered when the connection is back.

Each editor sees who else is here, listed under the text, and their carets in their colour, with their name. A caret is sent as the ID of the character before it, so it stays on the same spot while others type.

To run the browser-side end-to-end tests against the stack, including two editors on different gateways on purpose (each gateway is also published on its own port):

```bash
cd web
GATEWAY_URL=ws://localhost:8080/ws GATEWAY_URLS=ws://localhost:8091/ws,ws://localhost:8092/ws npx vitest run gateway.e2e
```

Run `make help` to list every target:

| Target | What it does |
| --- | --- |
| `make up` / `make down` | Start or stop local infrastructure |
| `make stack` | Build and start everything: the sync service, two gateways and the proxy |
| `make reset` | Stop infrastructure and delete its data |
| `make migrate` | Apply database migrations |
| `make build` | Build all services into `bin/` |
| `make wasm` | Build the CRDT WebAssembly module |
| `make web-wasm` | Build the module and copy it, with Go's `wasm_exec.js`, into `web/public` |
| `make web-install` | Install the web app's npm dependencies |
| `make web-dev` | Rebuild the module and start the web dev server |
| `make web-test` | Rebuild the module and run the web tests |
| `make test` | Run Go tests (the data layer's tests use a real Postgres through Docker) |
| `make test-short` | Run only the Go tests that need no Docker |
| `make cover` | Run tests with coverage and print the total |
| `make bench` | Run benchmarks |
| `make fuzz` | Fuzz the CRDT (`FUZZTIME=30s` per target by default) |
| `make lint` / `make fmt` | Lint or format Go code |
| `make proto` / `make proto-check` | Generate gRPC code / check it matches the contract |

## Key design decisions

| Decision | Reason |
| --- | --- |
| CRDT rather than Operational Transformation | No central transform logic; works offline; convergence is testable |
| Custom CRDT rather than Yjs | The merge algorithm is the core of the project |
| PostgreSQL as the source of truth | Transactions and queryable history; Redis and Kafka only carry copies |
| Transactional outbox | Prevents the database and Kafka from disagreeing (the dual-write problem) |
| Redis for live fan-out, Kafka for background work | Redis is fast but lossy; Kafka is durable and replayable |
| Ack only after commit | The client is never told an edit is saved when it is not |
| Restore creates a new revision | History is never destroyed |

## Roadmap

| Week | Goal | Status |
| --- | --- | --- |
| 0 | Repository, tooling, CI | Done |
| 1 | CRDT core with property tests; WebAssembly build | Done: CRDT with property and fuzz tests, running in the browser; shared editor syncing between tabs |
| 2 | WebSocket + PostgreSQL; split into services over gRPC | Done: data layer, WebSocket gateway, sync service over gRPC, browser editing through the server, Compose stack, and integration tests through every layer |
| 3 | Redis fan-out, presence, offline editing, failure tests | In progress: Redis fan-out between gateways, two gateways behind a proxy, cross-gateway tests, presence and live cursors, offline editing, gap recovery, failure tests |
| 4 | Outbox + Kafka workers, metrics, load test, demo | In progress: outbox relay to Kafka, snapshot worker, loading from snapshots |

Day-by-day notes are in [track/](track/README.md).

### CRDT benchmarks so far

Measured on an Intel i7-1165G7 laptop with a 10,000-character document. Run them yourself with `make bench`.

| Operation | Cost |
| --- | --- |
| Type a character at the end | about 0.5 µs |
| Type a character in the middle | about 6 to 15 µs |
| Apply 10,000 remote ops in order | about 4 to 5 ms |
| Render the full text | about 0.12 ms |

End-to-end latency and throughput will be published here once the load tests run.
