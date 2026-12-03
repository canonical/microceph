//go:build ignore

package database

// This file is never compiled. It exists only for `make update-schema`.
//
// Entities that join core_cluster_members (db tag `join=core_cluster_members.name`)
// make lxd-generate look up the registered `coreClusterMemberID` statement in this
// package or in the `-d` package. Since microcluster v3 that statement lives in
// the internal cluster package, which lxd-generate cannot see, so it is mirrored
// here. lxd-generate parses every non-test .go file regardless of build
// constraints, while the build ignores this one, so no unused statement is
// registered at runtime.

import (
	cluster "github.com/canonical/microcluster/v3/microcluster/db"
)

var coreClusterMemberID = cluster.RegisterStmt(`
SELECT core_cluster_members.id FROM core_cluster_members
  WHERE core_cluster_members.name = ?
`)
