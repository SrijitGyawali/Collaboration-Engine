// What the browser keeps of a document between visits, in IndexedDB: every
// op it has, which of its own the server has not acknowledged, and the last
// sequence number with none missing. With that, reopening the page shows the
// document at once, and edits made offline survive a reload.
//
// All tabs of a document share one copy. That is safe because everything in
// it only grows: ops are identified by ID, and lastSeq is always written in
// the same transaction as (or after) the ops it covers.

import type { WireOp } from "@/lib/crdt";
import { opKey } from "./server-protocol";

/** What was saved for a document. */
export interface SavedDocument {
  /** Every saved op; an op never comes before one it depends on. */
  ops: WireOp[];
  /** Own ops not acknowledged when they were saved, in the same order. */
  unacked: WireOp[];
  lastSeq: number;
}

export interface OfflineStore {
  load(): Promise<SavedDocument>;
  /** Saves local edits, as unacknowledged. */
  addLocal(ops: WireOp[]): void;
  /** Saves ops received from the server, and how far history is complete. */
  addRemote(ops: WireOp[], lastSeq: number): void;
  /** The server has stored these ops. */
  acked(opKeys: string[], lastSeq: number): void;
  /** The server refused this op: it is dropped altogether. */
  rejected(key: string): void;
  close(): void;
}

const OPS = "ops";
const UNACKED = "unacked";
const META = "meta";

const done = <T>(req: IDBRequest<T>): Promise<T> =>
  new Promise((resolve, reject) => {
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error ?? new Error("IndexedDB request failed"));
  });

/**
 * Parents always have smaller Lamport counters than the ops that refer to
 * them, so this order never puts an op before one it needs.
 */
const byCounter = (a: WireOp, b: WireOp) =>
  a.id.counter - b.id.counter || (a.id.replica < b.id.replica ? -1 : a.id.replica > b.id.replica ? 1 : 0);

/** Opens the saved copy of docId; rejects if IndexedDB is not available. */
export async function openOfflineStore(docId: string, factory: IDBFactory = indexedDB): Promise<OfflineStore> {
  const req = factory.open("collab-engine", 1);
  req.onupgradeneeded = () => {
    for (const name of [OPS, UNACKED]) req.result.createObjectStore(name, { keyPath: ["doc", "key"] });
    req.result.createObjectStore(META, { keyPath: "doc" });
  };
  return new IndexedDBStore(await done(req), docId);
}

interface Row {
  doc: string;
  key: string;
  op: WireOp;
}

class IndexedDBStore implements OfflineStore {
  #db: IDBDatabase;
  #doc: string;
  /**
   * Set when a write fails (disk full, for example). Nothing is saved after
   * that: a lastSeq written past a lost op would hide that op for good.
   */
  #broken = false;

  constructor(db: IDBDatabase, doc: string) {
    this.#db = db;
    this.#doc = doc;
  }

  async load(): Promise<SavedDocument> {
    const tx = this.#db.transaction([OPS, UNACKED, META]);
    // Every key [doc, x]: in IndexedDB an array sorts after any string.
    const range = IDBKeyRange.bound([this.#doc], [this.#doc, []]);
    const [ops, unacked, meta] = await Promise.all([
      done(tx.objectStore(OPS).getAll(range) as IDBRequest<Row[]>),
      done(tx.objectStore(UNACKED).getAll(range) as IDBRequest<Row[]>),
      done(tx.objectStore(META).get(this.#doc) as IDBRequest<{ lastSeq: number } | undefined>),
    ]);
    return {
      ops: ops.map((r) => r.op).sort(byCounter),
      unacked: unacked.map((r) => r.op).sort(byCounter),
      lastSeq: meta?.lastSeq ?? 0,
    };
  }

  addLocal(ops: WireOp[]): void {
    this.#write((tx) => {
      this.#putAll(tx, OPS, ops);
      this.#putAll(tx, UNACKED, ops);
    });
  }

  addRemote(ops: WireOp[], lastSeq: number): void {
    this.#write((tx) => {
      this.#putAll(tx, OPS, ops);
      this.#advance(tx, lastSeq);
    });
  }

  acked(opKeys: string[], lastSeq: number): void {
    this.#write((tx) => {
      for (const key of opKeys) tx.objectStore(UNACKED).delete([this.#doc, key]);
      this.#advance(tx, lastSeq);
    });
  }

  rejected(key: string): void {
    this.#write((tx) => {
      tx.objectStore(OPS).delete([this.#doc, key]);
      tx.objectStore(UNACKED).delete([this.#doc, key]);
    });
  }

  close(): void {
    this.#db.close(); // pending writes finish first
  }

  #putAll(tx: IDBTransaction, store: string, ops: WireOp[]): void {
    for (const op of ops) tx.objectStore(store).put({ doc: this.#doc, key: opKey(op.id), op } satisfies Row);
  }

  /** Raises lastSeq; another tab may already have got further. */
  #advance(tx: IDBTransaction, lastSeq: number): void {
    const meta = tx.objectStore(META);
    const req = meta.get(this.#doc) as IDBRequest<{ lastSeq: number } | undefined>;
    req.onsuccess = () => {
      if (lastSeq > (req.result?.lastSeq ?? 0)) meta.put({ doc: this.#doc, lastSeq });
    };
  }

  #write(fn: (tx: IDBTransaction) => void): void {
    if (this.#broken) return;
    const fail = (err: unknown) => {
      if (!this.#broken) console.warn("sync: edits are no longer saved in this browser:", err);
      this.#broken = true;
    };
    try {
      const tx = this.#db.transaction([OPS, UNACKED, META], "readwrite");
      tx.onabort = () => fail(tx.error);
      fn(tx);
    } catch (err) {
      fail(err);
    }
  }
}
