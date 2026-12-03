import { lstatSync } from "node:fs";
import { isAbsolute } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { pathToFileURL } from "node:url";

const names = ["apps.shaulavo.dev", "apps.sprockt.dev"];

function isOwnerID(value: string): boolean {
  const key = Buffer.from(value, "base64url");
  return key.length === 32 && key.toString("base64url") === value;
}

function transfer(database: string, edgeBackup: string, oldOwner: string, newOwner: string): number {
  if (!isAbsolute(database) || !isAbsolute(edgeBackup) || database === edgeBackup
    || !lstatSync(database).isFile() || !lstatSync(edgeBackup).isFile()) {
    throw new Error("Use distinct absolute paths for the existing PC database and the frozen edge backup");
  }
  if (!isOwnerID(oldOwner) || !isOwnerID(newOwner) || oldOwner === newOwner) {
    throw new Error("Use distinct canonical Mesh identities for the old edge and PC");
  }

  const db = new DatabaseSync(database);
  try {
    const edge = pathToFileURL(edgeBackup);
    edge.searchParams.set("mode", "ro");
    db.prepare("ATTACH DATABASE ? AS old_edge").run(edge.href);
    db.exec("PRAGMA busy_timeout = 5000; PRAGMA synchronous = FULL; BEGIN IMMEDIATE");
    const schemas = db.prepare(`
      SELECT
        (SELECT max(version_id) FROM main.goose_db_version WHERE is_applied = 1) AS pc,
        (SELECT max(version_id) FROM old_edge.goose_db_version WHERE is_applied = 1) AS edge
    `).get();
    if (schemas?.pc !== 17 || schemas.edge !== 13) {
      throw new Error("Expected a Goose 17 PC database and a Goose 13 edge backup");
    }
    const existing = db.prepare("SELECT count(*) AS count FROM main.app_names").get();
    if (existing?.count !== 0) {
      throw new Error("The PC database must have no existing app hostname reservations");
    }
    const claims = db.prepare("SELECT owner_id, active FROM old_edge.app_names WHERE hostname IN (?, ?)").all(...names);
    if (claims.length !== names.length || claims.some((claim) => claim.active !== 1)) {
      throw new Error("Both management hostnames must have active legacy reservations");
    }
    if (claims.some((claim) => claim.owner_id !== oldOwner)) {
      throw new Error("Both management reservations must belong to the expected old edge");
    }
    const state = db.prepare(`
      INSERT INTO main.private_app_state (key, data)
      SELECT key, data FROM old_edge.private_app_state WHERE key IN ('apps.edge', 'browser-auth-v1')
    `).run();
    if (state.changes !== 2) {
      throw new Error("The edge backup must supply both the app registry and browser authorization");
    }
    const result = db.prepare(`
      INSERT INTO main.app_names (hostname, owner_id, active)
      SELECT hostname, CASE WHEN hostname IN (?, ?) THEN ? ELSE owner_id END, active
      FROM old_edge.app_names
    `).run(...names, newOwner);
    db.exec("COMMIT");
    return result.changes;
  } finally {
    db.close();
  }
}

const [database, edgeBackup, oldOwner, newOwner] = process.argv.slice(2);
if (process.argv.length !== 6 || !database || !edgeBackup || !oldOwner || !newOwner) {
  throw new Error("Usage: node scripts/transfer-n8-management-reservations.mts PC_DB EDGE_BACKUP EDGE_ID PC_ID");
}
const reservations = transfer(database, edgeBackup, oldOwner, newOwner);
process.stdout.write(JSON.stringify({ reservations, transferred: names.length }) + "\n");
