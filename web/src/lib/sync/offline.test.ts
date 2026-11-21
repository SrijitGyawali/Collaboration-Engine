// Offline editing across a reload: the saved copy, and delivering what an
// earlier visit left unsent.

import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { CRDT, WireOp } from "@/lib/crdt";
import { loadTestCRDT } from "@/test/load-crdt";
import { openOfflineStore } from "./offline-store";
import { CollabSession } from "./session";
import { websocketTransport, type SocketLike } from "./websocket-transport";

let crdt: CRDT;
let idb: IDBFactory;

beforeAll(async () => {
  vi.stubGlobal("IDBKeyRange", IDBKeyRange);
  crdt = await loadTestCRDT();
});
beforeEach(() => {
  idb = new IDBFactory();
});
afterEach(() => {
  vi.restoreAllMocks();
});

const op = (counter: number, replica = "me"): WireOp => ({ kind: "insert", id: { counter, replica }, value: "x" });

async function saved(doc = "doc") {
  const store = await openOfflineStore(doc, idb);
  const result = await store.load();
  store.close();
  return result;
}

describe("offline store", () => {
  it("starts empty", async () => {
    expect(await saved()).toEqual({ ops: [], unacked: [], lastSeq: 0 });
  });

  it("keeps ops, what is unacknowledged, and lastSeq across visits", async () => {
    const store = await openOfflineStore("doc", idb);
    store.addLocal([op(2), op(3)]);
    store.addRemote([op(1, "ann")], 1);
    store.acked(["2@me"], 2);
    store.close();
    expect(await saved()).toEqual({ ops: [op(1, "ann"), op(2), op(3)], unacked: [op(3)], lastSeq: 2 });
  });

  it("orders ops by counter, not as text, so parents come first", async () => {
    const store = await openOfflineStore("doc", idb);
    store.addLocal([op(10), op(9), op(2)]);
    store.close();
    expect((await saved()).ops.map((o) => o.id.counter)).toEqual([2, 9, 10]);
  });

  it("never moves lastSeq back, when a slower tab writes after a faster one", async () => {
    const store = await openOfflineStore("doc", idb);
    store.addRemote([op(1, "ann")], 9);
    store.addRemote([op(2, "ann")], 4);
    store.close();
    expect((await saved()).lastSeq).toBe(9);
  });

  it("forgets a rejected op entirely", async () => {
    const store = await openOfflineStore("doc", idb);
    store.addLocal([op(1)]);
    store.rejected("1@me");
    store.close();
    expect(await saved()).toEqual({ ops: [], unacked: [], lastSeq: 0 });
  });

  it("keeps documents apart, even when one name starts with another", async () => {
    const store = await openOfflineStore("doc", idb);
    store.addLocal([op(1)]);
    store.close();
    expect((await saved("doc2")).ops).toEqual([]);
    expect((await saved("do")).ops).toEqual([]);
  });
});

class FakeSocket implements SocketLike {
  readyState = 0;
  sent: Record<string, unknown>[] = [];
  onopen: SocketLike["onopen"] = null;
  onmessage: SocketLike["onmessage"] = null;
  onclose: SocketLike["onclose"] = null;
  onerror: SocketLike["onerror"] = null;
  send(data: string): void {
    this.sent.push(JSON.parse(data) as Record<string, unknown>);
  }
  close(code = 1000, reason = ""): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }
  open(): void {
    this.readyState = 1;
    this.onopen?.({});
  }
  receive(msg: unknown): void {
    this.onmessage?.({ data: JSON.stringify(msg) });
  }
}

/** One visit to the page: opens the saved copy and starts the editor on it. */
async function visit(replica: string) {
  const sockets: FakeSocket[] = [];
  const store = await openOfflineStore("doc", idb);
  const before = await store.load();
  const transport = websocketTransport({
    url: "ws://test/ws",
    docId: "doc",
    replica,
    createSocket: () => {
      const s = new FakeSocket();
      sockets.push(s);
      return s;
    },
    backoff: { initialMs: 1, maxMs: 1 },
    offline: { store, ...before },
  });
  const session = new CollabSession(crdt, transport, replica);
  session.restore(before.ops);
  const leave = () => {
    session.close();
    store.close();
  };
  return { session, sockets, leave };
}

const ackAll = (s: FakeSocket, firstSeq: number) => {
  const ops = s.sent.filter((m) => m.type === "ops").flatMap((m) => m.ops as WireOp[]);
  s.receive({ type: "ack", acks: ops.map((o, i) => ({ opId: `${o.id.counter}@${o.id.replica}`, seq: firstSeq + i })) });
};

describe("editing offline across a reload", () => {
  it("shows the text at once and delivers it under its original author, before joining", async () => {
    const first = await visit("one");
    first.session.applyLocal({ pos: 0, deleteCount: 0, insert: "hi" }); // never connected
    first.leave();

    const second = await visit("two");
    expect(second.session.text).toBe("hi");
    expect(second.sockets).toHaveLength(1);
    const [draining] = second.sockets;
    draining.open();
    expect(draining.sent[0]).toMatchObject({ type: "join", replica: "one" });
    // Typed while the old edits are still on their way, on top of them.
    second.session.applyLocal({ pos: 2, deleteCount: 0, insert: "!" });
    draining.receive({ type: "joined", doc: "doc" });
    expect((draining.sent[1].ops as WireOp[]).map((o) => o.id.replica)).toEqual(["one", "one"]);
    ackAll(draining, 1);

    await vi.waitFor(() => expect(second.sockets).toHaveLength(2));
    const main = second.sockets[1];
    main.open();
    expect(main.sent[0]).toMatchObject({ type: "join", replica: "two", lastSeq: 0 });
    main.receive({ type: "joined", doc: "doc" });
    expect((main.sent[1].ops as WireOp[])[0]).toMatchObject({ id: { replica: "two" }, value: "!" });
    ackAll(main, 3);
    second.leave();
    expect((await saved()).unacked).toEqual([]);
  });

  it("retries a delivery that was cut off, with only what is left", async () => {
    const first = await visit("one");
    first.session.applyLocal({ pos: 0, deleteCount: 0, insert: "ab" });
    first.leave();

    const second = await visit("two");
    const [cut] = second.sockets;
    cut.open();
    cut.receive({ type: "joined", doc: "doc" });
    cut.receive({ type: "ack", acks: [{ opId: "1@one", seq: 1 }] });
    cut.close(1006);

    await vi.waitFor(() => expect(second.sockets).toHaveLength(2));
    const again = second.sockets[1];
    again.open();
    again.receive({ type: "joined", doc: "doc" });
    expect((again.sent[1].ops as WireOp[]).map((o) => o.id.counter)).toEqual([2]);
    second.leave();
  });

  it("drops a leftover the server refuses instead of retrying it forever", async () => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
    const first = await visit("one");
    first.session.applyLocal({ pos: 0, deleteCount: 0, insert: "a" });
    first.leave();

    const second = await visit("two");
    second.sockets[0].open();
    second.sockets[0].receive({ type: "joined", doc: "doc" });
    second.sockets[0].receive({ type: "ack", acks: [{ opId: "1@one", error: "no" }] });
    await vi.waitFor(() => expect(second.sockets).toHaveLength(2));
    second.leave();
    expect(await saved()).toMatchObject({ ops: [], unacked: [] });
  });

  it("joins from the saved lastSeq", async () => {
    const first = await visit("one");
    first.sockets[0].open();
    first.sockets[0].receive({ type: "remote", ops: [{ seq: 1, op: op(1, "ann") }] });
    first.sockets[0].receive({ type: "joined", doc: "doc", seq: 1 });
    first.leave();

    const second = await visit("two");
    second.sockets[0].open();
    expect(second.sockets[0].sent[0]).toMatchObject({ type: "join", replica: "two", lastSeq: 1 });
    expect(second.session.text).toBe("x");
    second.leave();
  });
});
