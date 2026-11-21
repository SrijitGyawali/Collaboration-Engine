// Offline editing against a running stack; see gateway.e2e.test.ts for how to
// run it. Skipped unless GATEWAY_URL is set.

import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { beforeAll, describe, expect, it, vi } from "vitest";

import type { CRDT } from "@/lib/crdt";
import { loadTestCRDT } from "@/test/load-crdt";
import { openOfflineStore } from "./offline-store";
import { CollabSession, randomReplicaId } from "./session";
import { websocketTransport } from "./websocket-transport";

const url = process.env.GATEWAY_URL;
let crdt: CRDT;

beforeAll(async () => {
  vi.stubGlobal("IDBKeyRange", IDBKeyRange);
  if (url) crdt = await loadTestCRDT();
});

async function visit(doc: string, idb: IDBFactory, gateway: string) {
  const store = await openOfflineStore(doc, idb);
  const saved = await store.load();
  const replica = randomReplicaId();
  const transport = websocketTransport({
    url: gateway,
    docId: doc,
    replica,
    backoff: { initialMs: 50, maxMs: 200 },
    offline: { store, ...saved },
  });
  const session = new CollabSession(crdt, transport, replica);
  session.restore(saved.ops);
  return {
    session,
    leave: () => {
      session.close();
      store.close();
    },
  };
}

describe.skipIf(!url)("editing offline, through a running gateway", () => {
  it("delivers edits made offline and reloaded, to everyone", async () => {
    const doc = `e2e-reload-${Date.now()}`;
    const mine = new IDBFactory();
    const text = (v: { session: CollabSession }, want: string) =>
      vi.waitFor(() => expect(v.session.text).toBe(want), { timeout: 5000 });

    const friend = await visit(doc, new IDBFactory(), url!);
    const online = await visit(doc, mine, url!);
    online.session.applyLocal({ pos: 0, deleteCount: 0, insert: "online" });
    await text(friend, "online");
    await new Promise((r) => setTimeout(r, 200)); // let the ack reach the disk
    online.leave();

    // Nothing listens on port 9: this visit has no connection at all.
    const offline = await visit(doc, mine, "ws://127.0.0.1:9/ws");
    expect(offline.session.text).toBe("online");
    offline.session.applyLocal({ pos: 6, deleteCount: 0, insert: ", then offline" });
    friend.session.applyLocal({ pos: 0, deleteCount: 0, insert: "> " });
    offline.leave();

    const back = await visit(doc, mine, url!);
    expect(back.session.text).toBe("online, then offline");
    await text(back, "> online, then offline");
    await text(friend, "> online, then offline");
    back.leave();
    friend.leave();

    await vi.waitFor(async () => {
      const store = await openOfflineStore(doc, mine);
      expect((await store.load()).unacked).toEqual([]);
      store.close();
    });
  });
});
