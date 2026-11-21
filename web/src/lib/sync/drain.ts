// Delivers edits left behind by an earlier visit.
//
// The server only accepts ops from the replica that made them, and a page
// always starts with a new replica name (reusing the old one could reissue
// an op ID whose op never reached the disk). So leftover ops are sent over a
// short connection of their own, joined under their original name.

import type { WireOp } from "@/lib/crdt";
import { opKey, parseServerMessage } from "./server-protocol";
import type { SocketLike } from "./websocket-transport";

export interface DrainOptions {
  url: string;
  docId: string;
  /** Skips the history already held. */
  lastSeq: number;
  createSocket: (url: string) => SocketLike;
  /** Told each op the server has settled: stored, or refused with error. */
  onSettled: (key: string, error?: string) => void;
}

const BATCH = 500;

/**
 * Sends ops, one connection per author, and resolves once every one is
 * settled. Rejects if a connection closes first; resending is always safe,
 * so the caller just tries again with whatever is left.
 */
export async function drain(ops: WireOp[], options: DrainOptions): Promise<void> {
  const byAuthor = new Map<string, WireOp[]>();
  for (const op of ops) {
    const list = byAuthor.get(op.id.replica);
    if (list) list.push(op);
    else byAuthor.set(op.id.replica, [op]);
  }
  for (const [replica, list] of byAuthor) {
    await drainOne(replica, list, options);
  }
}

function drainOne(replica: string, ops: WireOp[], o: DrainOptions): Promise<void> {
  return new Promise((resolve, reject) => {
    const left = new Set(ops.map((op) => opKey(op.id)));
    const socket = o.createSocket(o.url);
    socket.onopen = () => socket.send(JSON.stringify({ type: "join", doc: o.docId, replica, lastSeq: o.lastSeq }));
    socket.onerror = () => {}; // a close event always follows
    socket.onclose = (e) => reject(new Error(`connection closed (${e.code}) with ${left.size} edits unsent`));
    socket.onmessage = (e) => {
      const msg = parseServerMessage(e.data);
      if (msg?.type === "joined") {
        for (let i = 0; i < ops.length; i += BATCH) {
          socket.send(JSON.stringify({ type: "ops", ops: ops.slice(i, i + BATCH) }));
        }
      } else if (msg?.type === "ack") {
        for (const ack of msg.acks) {
          if (left.delete(ack.opId)) o.onSettled(ack.opId, ack.error);
        }
        if (left.size === 0) {
          resolve(); // before close, whose handler would reject
          socket.close(1000, "done");
        }
      }
    };
  });
}
