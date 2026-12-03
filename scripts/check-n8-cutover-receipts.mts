import { lstatSync } from "node:fs";
import { isAbsolute } from "node:path";
import { DatabaseSync } from "node:sqlite";

function openSnapshot(path: string): DatabaseSync {
  if (!isAbsolute(path) || !lstatSync(path).isFile()) {
    throw new Error("Use absolute paths to existing SQLite snapshots");
  }
  return new DatabaseSync(path, { readOnly: true });
}

function state(db: DatabaseSync, key: string, encoding: "text" | "hex"): string {
  const statement = encoding === "hex" ? "hex(data)" : "CAST(data AS TEXT)";
  const row = db.prepare(`SELECT ${statement} AS value FROM private_app_state WHERE key = ?`).get(key);
  if (typeof row?.value !== "string") {
    throw new Error(`Missing snapshot state for ${key}`);
  }
  return row.value;
}

function snapshot(pcPath: string, edgePath: string, owner: string) {
  const pc = openSnapshot(pcPath);
  let edge: DatabaseSync | undefined;
  try {
    edge = openSnapshot(edgePath);
    const registry = state(edge, "apps.edge", "text");
    const origin = state(pc, "apps.origin", "text");
    const ownerPath = `$.owners.${owner}`;
    const receipt = pc.prepare(`
        WITH input(registry, origin, sequence_path, id_path) AS (VALUES (?, ?, ?, ?))
        SELECT json(registry) = registry AND json(origin) = origin AS compact,
          json_remove(registry, sequence_path, id_path) AS registry,
          json_remove(origin, '$.sequence') AS origin,
          json_extract(registry, sequence_path) AS edge_seq,
          json_extract(origin, '$.sequence') AS origin_seq,
          json_extract(registry, id_path) AS id,
          json_type(origin, '$.pending') AS pending
        FROM input
    `).get(registry, origin, ownerPath + ".sequence", ownerPath + ".id");
    if (receipt?.compact !== 1) {
      throw new Error("Expected compact legacy state to compare the unchanged bytes");
    }
    if (receipt.pending !== null && receipt.pending !== "null") {
      throw new Error("The PC origin has a pending envelope");
    }
    const sequence = receipt.edge_seq;
    if (typeof sequence !== "number" || !Number.isSafeInteger(sequence) || sequence < 0
      || sequence !== receipt.origin_seq || typeof receipt.id !== "string" || !receipt.id) {
      throw new Error("The edge and PC must record the same settled receipt sequence");
    }
    return {
      sequence,
      receiptID: receipt.id,
      registry: receipt.registry,
      origin: receipt.origin,
      browser: state(edge, "browser-auth-v1", "hex"),
      names: JSON.stringify(edge.prepare("SELECT hostname, owner_id, active FROM app_names ORDER BY hostname").all()),
    };
  } finally {
    edge?.close();
    pc.close();
  }
}

const [oldPC, oldEdge, newPC, newEdge, owner] = process.argv.slice(2);
if (process.argv.length !== 7 || !oldPC || !oldEdge || !newPC || !newEdge || !owner) {
  throw new Error("Usage: node scripts/check-n8-cutover-receipts.mts REHEARSED_PC REHEARSED_EDGE FROZEN_PC FROZEN_EDGE PC_ID");
}
const key = Buffer.from(owner, "base64url");
if (key.length !== 32 || key.toString("base64url") !== owner) {
  throw new Error("Use the canonical Mesh identity for PC");
}

const old = snapshot(oldPC, oldEdge, owner);
const current = snapshot(newPC, newEdge, owner);
if (current.sequence < old.sequence || (current.sequence === old.sequence && current.receiptID !== old.receiptID)) {
  throw new Error("The settled receipt regressed or changed without advancing");
}
if (current.registry !== old.registry || current.origin !== old.origin
  || current.browser !== old.browser || current.names !== old.names) {
  throw new Error("App state, hostname reservations, or browser authorization changed since rehearsal");
}
process.stdout.write(JSON.stringify({ previousSequence: old.sequence, sequence: current.sequence }) + "\n");
