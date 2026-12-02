// Package database provides the database access functions and schema.
package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/canonical/lxd/lxd/db/query"
	cluster "github.com/canonical/microcluster/v3/microcluster/db"
)

// SchemaExtensions is a list of schema extensions that can be passed to the MicroCluster daemon.
// Each entry will increase the database schema version by one, and will be applied after internal schema updates.
var SchemaExtensions = []cluster.Update{
	schemaUpdate1,
	schemaUpdate2,
	schemaUpdate3,
	schemaUpdate4,
	schemaUpdate5,
	schemaUpdate6,
	schemaUpdate7,
	schemaUpdate8,
	schemaUpdate9,
	schemaUpdate10,
	schemaUpdate11,
	schemaUpdate12,
	schemaUpdate13,
}

// getClusterTableName returns the name of the table that holds the record of cluster members from sqlite_master.
// Prior to microcluster V2, this table was called `internal_cluster_members`, but now it is `core_cluster_members`.
// Since extensions to the database may be at an earlier version (either 1, 2, or 3), this helper will dynamically determine the table name to use.
func getClusterTableName(ctx context.Context, tx *sql.Tx) (string, error) {
	stmt := "SELECT name FROM sqlite_master WHERE name = 'internal_cluster_members' OR name = 'core_cluster_members'"
	tables, err := query.SelectStrings(ctx, tx, stmt)
	if err != nil {
		return "", err
	}

	if len(tables) != 1 || tables[0] == "" {
		return "", fmt.Errorf("no cluster members table found")
	}

	return tables[0], nil
}

func schemaUpdate1(ctx context.Context, tx *sql.Tx) error {
	tableName, err := getClusterTableName(ctx, tx)
	if err != nil {
		return err
	}

	stmt := fmt.Sprintf(`
CREATE TABLE config (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  key                           TEXT     NOT  NULL,
  value                         TEXT     NOT  NULL,
  UNIQUE(key)
);

CREATE TABLE disks (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER  NOT  NULL,
  path                          TEXT     NOT  NULL,
  osd                           INTEGER  NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "%s" (id) ON DELETE CASCADE,
  UNIQUE(member_id, path),
  UNIQUE(osd)
);

CREATE TABLE services (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER  NOT  NULL,
  service                       TEXT     NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "%s" (id) ON DELETE CASCADE,
  UNIQUE(member_id, service)
);
  `, tableName, tableName)

	_, err = tx.Exec(stmt)

	return err
}

// Adds client config table in database schema.
func schemaUpdate2(ctx context.Context, tx *sql.Tx) error {
	tableName, err := getClusterTableName(ctx, tx)
	if err != nil {
		return err
	}

	stmt := fmt.Sprintf(`
CREATE TABLE client_config (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER,
  key                           TEXT     NOT  NULL,
  value                         TEXT     NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "%s" (id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX cc_index ON client_config(coalesce(member_id, 0), key);
  `, tableName)

	_, err = tx.Exec(stmt)

	return err
}

// schemaUpdate3 generates the diskpaths table, copying the data from the disks table.
func schemaUpdate3(ctx context.Context, tx *sql.Tx) error {
	tableName, err := getClusterTableName(ctx, tx)
	if err != nil {
		return err
	}

	stmt := fmt.Sprintf(`
CREATE TABLE disks2 (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER  NOT  NULL,
  path                          TEXT     NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "%s" (id) ON DELETE CASCADE,
  UNIQUE(member_id, path)
);
INSERT INTO disks2 (id, member_id, path)
SELECT osd, member_id, path FROM disks;
DROP TABLE disks;
ALTER TABLE disks2 RENAME TO disks;
  `, tableName)
	_, err = tx.Exec(stmt)

	return err
}

// schemaUpdate4 updates all tables referencing `internal_cluster_members` to now reference `core_cluster_members` instead.
func schemaUpdate4(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE disks2 (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER  NOT  NULL,
  path                          TEXT     NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "core_cluster_members" (id) ON DELETE CASCADE,
  UNIQUE(member_id, path)
);
INSERT INTO disks2 (id, member_id, path)
SELECT id, member_id, path FROM disks;
DROP TABLE disks;
ALTER TABLE disks2 RENAME TO disks;


DROP INDEX IF EXISTS cc_index;
CREATE TABLE client_config_new (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER,
  key                           TEXT     NOT  NULL,
  value                         TEXT     NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "core_cluster_members" (id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX cc_index ON client_config(coalesce(member_id, 0), key);
INSERT INTO client_config_new (id,member_id,key,value) SELECT id,member_id,key,value FROM client_config;
DROP TABLE client_config;
ALTER TABLE client_config_new RENAME TO client_config;


CREATE TABLE services_new (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id                     INTEGER  NOT  NULL,
  service                       TEXT     NOT  NULL,
  FOREIGN KEY (member_id) REFERENCES "core_cluster_members" (id) ON DELETE CASCADE,
  UNIQUE(member_id, service)
);

INSERT INTO services_new (id,member_id,service) SELECT id,member_id,service FROM services;
DROP TABLE services;
ALTER TABLE services_new RENAME TO services;
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate5 adds remote tables
func schemaUpdate5(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE remote (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  name                          TEXT     NOT  NULL,
  local_name                    TEXT     NOT  NULL,
  UNIQUE(name)
);
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate6 adds the service_groups and grouped_services tables
func schemaUpdate6(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE service_groups (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  service                       TEXT     NOT  NULL,
  group_id                      TEXT     NOT  NULL,
  config                        BLOB,
  UNIQUE (service, group_id)
);

CREATE TABLE grouped_services (
  id                            INTEGER  PRIMARY KEY AUTOINCREMENT NOT NULL,
  service_group_id              INTEGER  NOT  NULL,
  member_id                     INTEGER  NOT  NULL,
  info                          BLOB,
  FOREIGN KEY (service_group_id) REFERENCES "service_groups" (id) ON DELETE CASCADE,
  FOREIGN KEY (member_id) REFERENCES "core_cluster_members" (id) ON DELETE CASCADE
);
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate7 adds the host_tags table for per-host key/value metadata (e.g. availability zones).
// Tags are cascade-deleted when the associated cluster member is removed.
func schemaUpdate7(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE host_tags (
  id         INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id  INTEGER NOT NULL,
  key        TEXT    NOT NULL,
  value      TEXT    NOT NULL,
  FOREIGN KEY (member_id) REFERENCES "core_cluster_members" (id) ON DELETE CASCADE,
  UNIQUE(member_id, key)
);
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate8 adds the cluster_lifecycle table (CE142). It is a single-row
// table tracking Ceph bootstrap lifecycle state for role-managed deployments:
// MicroCluster can be initialized while Ceph bootstrap is deferred.
//
// For clusters already bootstrapped via the legacy SimpleBootstrapper path
// (which writes fsid and keyring.client.admin config rows), the singleton row
// is backfilled to state=bootstrapped so GET /placement reports the correct
// state and a stray bootstrap-ceph is a no-op.
func schemaUpdate8(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE cluster_lifecycle (
  id                    INTEGER PRIMARY KEY NOT NULL DEFAULT 1,
  ceph_bootstrap_state  TEXT    NOT NULL DEFAULT 'not_bootstrapped',
  ceph_bootstrap_target TEXT,
  detail                TEXT,
  CONSTRAINT singleton CHECK (id = 1)
);
INSERT INTO cluster_lifecycle (id) VALUES (1);

-- Backfill: if the cluster was already bootstrapped via the legacy path
-- (fsid + admin keyring exist in the config table), mark the lifecycle row
-- as bootstrapped so it reflects reality.
UPDATE cluster_lifecycle
   SET ceph_bootstrap_state = 'bootstrapped'
 WHERE id = 1
   AND EXISTS (SELECT 1 FROM config WHERE key = 'fsid')
   AND EXISTS (SELECT 1 FROM config WHERE key = 'keyring.client.admin');
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate9 adds the placement_policy table (CE142). It is a single-row
// table storing the canonical desired role-managed declarative placement policy
// as a JSON blob -- each accepted PUT replaces it in full rather than amending
// it -- plus:
//   - active: whether a role-managed policy is active.
//   - last_refusal: the most recent placement refusal reason (e.g. keep-one
//     invariant) so operators and charms polling GET /1.0/placement can inspect
//     why the last placement PUT was rejected, separately from the bootstrap
//     lifecycle BlockedReason.
//   - apply_lock_token: backs the cluster-wide placement apply lock. 0 means
//     unlocked, any other value is the acquiring writer's token (its
//     acquisition time in Unix nanoseconds). The token doubles as a lease
//     timestamp so a lock held by a crashed daemon can be reclaimed once the
//     lease expires.
func schemaUpdate9(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE placement_policy (
  id               INTEGER PRIMARY KEY NOT NULL DEFAULT 1,
  active           INTEGER NOT NULL DEFAULT 0,
  policy_json      TEXT,
  last_refusal     TEXT DEFAULT NULL,
  apply_lock_token INTEGER NOT NULL DEFAULT 0,
  CONSTRAINT singleton CHECK (id = 1)
);
INSERT INTO placement_policy (id) VALUES (1);
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate10 removes stale member-named monitor-host config during
// upgrade and ensures a member's monitor-host config is removed atomically
// when MicroCluster removes that member. Numeric config suffixes are retained
// because they are used for monitor entries adopted from an external Ceph
// cluster rather than names of MicroCeph members.
func schemaUpdate10(ctx context.Context, tx *sql.Tx) error {
	tableName, err := getClusterTableName(ctx, tx)
	if err != nil {
		return err
	}

	stmt := fmt.Sprintf(`
DELETE FROM config
WHERE key GLOB 'mon.host.*'
  AND substr(key, 10) GLOB '*[^0-9]*'
  AND NOT EXISTS (
    SELECT 1
      FROM "%s"
     WHERE name = substr(config.key, 10)
  );

CREATE TRIGGER delete_member_mon_host_config
AFTER DELETE ON "%s"
WHEN OLD.name GLOB '*[^0-9]*'
BEGIN
  DELETE FROM config WHERE key = 'mon.host.' || OLD.name;
END;
`, tableName, tableName)
	_, err = tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate11 records each member's last successfully applied RGW frontend.
// TLS material stays on the member and is never replicated in this table.
func schemaUpdate11(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE rgw_frontends (
  id         INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
  member_id  INTEGER NOT NULL,
  port       INTEGER NOT NULL DEFAULT 0,
  ssl_port   INTEGER NOT NULL DEFAULT 0,
  ssl        INTEGER NOT NULL DEFAULT 0,
  FOREIGN KEY (member_id) REFERENCES "core_cluster_members" (id) ON DELETE CASCADE,
  UNIQUE(member_id)
);
`
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate12 adds the auth_rotation table. It is a single-row
// table tracking CephX authentication key rotation state, stage progress,
// blockers, and concurrency lock tokens.
//
// The auth_rotation table is version 12 — not 10 — because main's
// pre-existing schemaUpdate10 (mon.host member cleanup) and schemaUpdate11
// (rgw_frontends) were already merged into this branch before the auth
// rotation feature landed; renumbering them would break the schema version
// counter for clusters that already applied those versions.
func schemaUpdate12(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE auth_rotation (
  id               INTEGER PRIMARY KEY NOT NULL DEFAULT 1,
  target_key_type  TEXT,
  state            TEXT NOT NULL DEFAULT 'idle',
  stage            TEXT NOT NULL DEFAULT '',
  client_name      TEXT DEFAULT NULL,
  step_progress    TEXT,
  blocker          TEXT,
  detail           TEXT,
  apply_lock_token INTEGER NOT NULL DEFAULT 0,
  CONSTRAINT singleton CHECK (id = 1)
);
INSERT INTO auth_rotation (id) VALUES (1);
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate12 adds the failure_domain_lock table. It is a single-row table
// backing the cluster-wide failure domain transition lock: the OSD add and
// removal paths read the current CRUSH rule state and then update rules and
// pool placements in separate cluster-visible steps, and the lock serializes
// those read-modify cycles across members so a stale transition cannot revert
// a concurrent one (e.g. a host switch reverting a rack promotion completed
// in between). lock_token 0 means unlocked; any other value is the acquiring
// writer's token (its acquisition time in Unix nanoseconds), doubling as a
// lease timestamp so a lock held by a crashed daemon can be reclaimed once
// the lease expires.
func schemaUpdate12(ctx context.Context, tx *sql.Tx) error {
	stmt := `
CREATE TABLE failure_domain_lock (
  id         INTEGER PRIMARY KEY NOT NULL DEFAULT 1,
  lock_token INTEGER NOT NULL DEFAULT 0,
  CONSTRAINT singleton CHECK (id = 1)
);
INSERT INTO failure_domain_lock (id) VALUES (1);
  `
	_, err := tx.ExecContext(ctx, stmt)

	return err
}

// schemaUpdate13 adds a removing_since column to the disks table. OSDs whose
// removal is in flight keep their row (cleanup and retries need it) but are
// excluded from the failure domain scaling counts, so a concurrent disk add
// cannot count a drained-but-not-yet-deleted OSD as a remaining host. The
// marking time (unix nanoseconds, 0 when not being removed) lets the daemon
// distinguish removal flags left by a crash from flags of removals in flight.
func schemaUpdate13(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `ALTER TABLE disks ADD COLUMN removing_since INTEGER NOT NULL DEFAULT 0;`)
	return err
}
