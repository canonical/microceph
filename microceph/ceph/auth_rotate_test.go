package ceph

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
	mcDB "github.com/canonical/microcluster/v3/microcluster/db"
	mcTypes "github.com/canonical/microcluster/v3/microcluster/types"

	"github.com/canonical/microceph/microceph/api/types"
	"github.com/canonical/microceph/microceph/common"
	"github.com/canonical/microceph/microceph/database"
	"github.com/canonical/microceph/microceph/interfaces"
	"github.com/canonical/microceph/microceph/mocks"
)

func TestParseMonCiphers(t *testing.T) {
	jsonSample := `{
		"auth_allowed_ciphers": [
			{"name": "aes", "type": 1},
			{"name": "aes256k", "type": 2}
		],
		"auth_preferred_cipher": {
			"name": "aes256k",
			"type": 2
		},
		"auth_service_cipher": {
			"name": "aes256k",
			"type": 2
		}
	}`

	ciphers := parseMonCiphers(jsonSample)
	assert.Equal(t, []string{"aes", "aes256k"}, ciphers.AuthAllowedCiphers)
	assert.Equal(t, "aes256k", ciphers.AuthPreferredCipher)
	assert.Equal(t, "aes256k", ciphers.AuthServiceCipher)

	// String fallback format
	jsonFallback := `{
		"auth_allowed_ciphers": "aes, aes256k",
		"auth_preferred_cipher": "aes",
		"auth_service_cipher": "aes"
	}`
	ciphersFallback := parseMonCiphers(jsonFallback)
	assert.Equal(t, []string{"aes", "aes256k"}, ciphersFallback.AuthAllowedCiphers)
	assert.Equal(t, "aes", ciphersFallback.AuthPreferredCipher)
	assert.Equal(t, "aes", ciphersFallback.AuthServiceCipher)
}

func TestGetMonCiphers(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	mockOutput := `{"auth_allowed_ciphers": [{"name": "aes256k"}], "auth_preferred_cipher": {"name": "aes256k"}}`
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "dump", "-f", "json").Return(mockOutput, nil).Once()

	ciphers, err := GetMonCiphers(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"aes256k"}, ciphers.AuthAllowedCiphers)
	assert.Equal(t, "aes256k", ciphers.AuthPreferredCipher)
}

func TestSetMonCiphers(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "set", "auth_allowed_ciphers", "aes,aes256k").Return("", nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "set", "auth_preferred_cipher", "aes256k").Return("", nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "set", "auth_service_cipher", "aes256k").Return("", nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "config", "set", "mon", "mon_auth_allow_insecure_key", "false").Return("", nil).Once()

	err := SetMonAllowedCiphers(context.Background(), []string{"aes", "aes256k"})
	require.NoError(t, err)

	err = SetMonPreferredCipher(context.Background(), "aes256k")
	require.NoError(t, err)

	err = SetMonServiceCipher(context.Background(), "aes256k")
	require.NoError(t, err)

	err = SetMonAllowInsecureKey(context.Background(), false)
	require.NoError(t, err)
}

func TestRotateEntityKey(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "rotate", "client.admin", "--key-type", "aes256k").
		Return("[client.admin]\n\tkey = AQB...==\n", nil).Once()

	keyring, err := RotateEntityKey(context.Background(), "client.admin", "aes256k")
	require.NoError(t, err)
	assert.Contains(t, keyring, "client.admin")
	assert.Contains(t, keyring, "key = AQB")

	// Without key-type
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "rotate", "osd.0").
		Return("[osd.0]\n\tkey = AQB...==\n", nil).Once()

	keyringOsd, err := RotateEntityKey(context.Background(), "osd.0", "")
	require.NoError(t, err)
	assert.Contains(t, keyringOsd, "osd.0")
}

func TestRotateEntityKeyToFile(t *testing.T) {
	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "ceph.keyring")

	origRotate := rotateEntityKeyFunc
	defer func() { rotateEntityKeyFunc = origRotate }()

	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		return "[client.admin]\n\tkey = TESTKEY==\n", nil
	}

	err := RotateEntityKeyToFile(context.Background(), "client.admin", "aes256k", destPath, 0600)
	require.NoError(t, err)

	content, err := os.ReadFile(destPath)
	require.NoError(t, err)
	assert.Equal(t, "[client.admin]\n\tkey = TESTKEY==\n", string(content))
}

func TestPendingKeyOperations(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "get-or-create-pending", "client.rgw", "-f", "json").
		Return(`{"auth": {"client.rgw": {"key": "ACTIVE", "pending_key": "PENDING"}}}`, nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "commit-pending", "client.rgw").
		Return("", nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "clear-pending", "client.rgw").
		Return("", nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "wipe-rotating-service-keys").
		Return("wiped rotating service keys!", nil).Once()

	pendingKey, err := GetOrCreatePendingKey(context.Background(), "client.rgw")
	require.NoError(t, err)
	assert.Equal(t, "PENDING", pendingKey)

	err = CommitPendingKey(context.Background(), "client.rgw")
	require.NoError(t, err)

	err = ClearPendingKey(context.Background(), "client.rgw")
	require.NoError(t, err)

	err = WipeRotatingServiceKeys(context.Background())
	require.NoError(t, err)
}

func TestGetOrCreatePendingKey(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	// 1. KeyRing::encode_formatted wraps the entity section; the pending key sits
	//    beside the active key.
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "get-or-create-pending", "client.rgw", "-f", "json").
		Return(`{"auth": {"client.rgw": {"key": "AQOLD==", "pending_key": "AQNEW=="}}}`, nil).Once()

	pendingKey, err := GetOrCreatePendingKey(context.Background(), "client.rgw")
	require.NoError(t, err)
	assert.Equal(t, "AQNEW==", pendingKey)

	// 2. A flat entity section is tolerated too.
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "get-or-create-pending", "client.flat", "-f", "json").
		Return(`{"key": "AQOLD==", "pending_key": "AQNEW=="}`, nil).Once()

	pendingKey, err = GetOrCreatePendingKey(context.Background(), "client.flat")
	require.NoError(t, err)
	assert.Equal(t, "AQNEW==", pendingKey)

	// 3. A missing pending_key is an error that must not leak the secrets from
	//    the output.
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "get-or-create-pending", "client.missing", "-f", "json").
		Return(`{"key": "AQOLD=="}`, nil).Once()

	_, err = GetOrCreatePendingKey(context.Background(), "client.missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no pending_key")
	assert.NotContains(t, err.Error(), "AQOLD==")
}

func TestParseAuthDumpKeys(t *testing.T) {
	jsonSample := `{
		"data": {
			"version": 15,
			"secrets": [
				{
					"entity": {"type": 2, "type_str": "mds", "id": "a"},
					"auth": {
						"key": {"type": 1, "type_str": "aes", "created": "2025-07-29T21:53:30.978646-0400"},
						"pending_key": {"type": 0, "type_str": "none", "created": "0.000000"}
					}
				},
				{
					"entity": {"type": 1, "type_str": "mon", "id": ""},
					"auth": {
						"key": {"type": 2, "type_str": "aes256k", "created": "2025-07-29T21:53:30.978646-0400"},
						"pending_key": {"type": 0, "type_str": "none", "created": "0.000000"}
					}
				},
				{
					"entity": {"type": 8, "type_str": "client", "id": "admin"},
					"auth": {
						"key": {"type": 2, "type_str": "aes256k", "created": "2025-07-29T21:53:30.978646-0400"},
						"pending_key": {"type": 2, "type_str": "aes256k", "created": "2025-07-29T22:00:00.000000-0400"}
					}
				}
			]
		}
	}`

	entries := parseAuthDumpKeys(jsonSample)
	require.Len(t, entries, 3)

	assert.Equal(t, "mds.a", entries[0].EntityName)
	assert.Equal(t, "aes", entries[0].KeyType)
	assert.Equal(t, "none", entries[0].PendingKeyType)

	assert.Equal(t, "mon.", entries[1].EntityName)
	assert.Equal(t, "aes256k", entries[1].KeyType)

	assert.Equal(t, "client.admin", entries[2].EntityName)
	assert.Equal(t, "aes256k", entries[2].KeyType)
	assert.Equal(t, "aes256k", entries[2].PendingKeyType)
}

func TestParseAuthHealthWarnings(t *testing.T) {
	jsonSample := `{
		"status": "HEALTH_WARN",
		"checks": {
			"AUTH_INSECURE_CLIENT_KEY_TYPE": {
				"severity": "HEALTH_WARN",
				"detail": [
					{"message": "entity client.admin using insecure key type: aes"},
					{"message": "entity client.fs using insecure key type: aes"}
				]
			},
			"AUTH_INSECURE_SERVICE_KEY_TYPE": {
				"severity": "HEALTH_ERR",
				"detail": [
					{"message": "entity osd.0 using insecure key type: aes"}
				]
			},
			"AUTH_INSECURE_SERVICE_TICKETS": {
				"severity": "HEALTH_ERR"
			},
			"AUTH_INSECURE_KEYS_ALLOWED": {
				"severity": "HEALTH_WARN"
			}
		}
	}`

	hw := parseAuthHealthWarnings(jsonSample)
	assert.True(t, hw.InsecureClientKeyType)
	assert.True(t, hw.InsecureServiceKeyType)
	assert.True(t, hw.InsecureServiceTickets)
	assert.True(t, hw.InsecureKeysAllowed)
	assert.False(t, hw.InsecureKeysCreatable)
	assert.False(t, hw.InsecureRotatingKeyType)

	assert.Len(t, hw.InsecureClientDetails, 2)
	assert.Contains(t, hw.InsecureClientDetails[0], "client.admin")
	assert.Len(t, hw.InsecureServiceDetails, 1)
	assert.Contains(t, hw.InsecureServiceDetails[0], "osd.0")
}

func TestParseClientSessionsAndCompatibility(t *testing.T) {
	jsonSample := `[
		{
			"name": "client.admin",
			"entity_name": "client.admin",
			"con_features_release": "squid",
			"con_features": 4611686018427387903,
			"remote_host": "node1",
			"open": true
		},
		{
			"name": "client.legacy",
			"entity_name": "client.legacy",
			"con_features_release": "octopus",
			"con_features": 1152921504606846975,
			"remote_host": "node2",
			"open": true
		}
	]`

	sessions := parseClientSessions(jsonSample)
	require.Len(t, sessions, 2)

	assert.Equal(t, "client.admin", sessions[0].EntityName)
	assert.Equal(t, "squid", sessions[0].ConFeaturesRelease)
	assert.True(t, ClientSupportsKeyType(sessions[0], "aes256k"))

	assert.Equal(t, "client.legacy", sessions[1].EntityName)
	assert.Equal(t, "octopus", sessions[1].ConFeaturesRelease)
	assert.False(t, ClientSupportsKeyType(sessions[1], "aes256k"))

	// aes is supported by both
	assert.True(t, ClientSupportsKeyType(sessions[0], "aes"))
	assert.True(t, ClientSupportsKeyType(sessions[1], "aes"))

	// Multi-mon wildcard tell: ceph prefixes each target's output with
	// 'mon.<id>: ', which made the whole payload unparseable before, so no
	// client was ever reported on a normal 3-mon cluster.
	tellOutput := "mon.a: " + strings.ReplaceAll(jsonSample, "\n", "") + "\n" +
		"mon.b: [{\"name\":\"client.cinder\",\"entity_name\":\"client.cinder\",\"con_features_release\":\"quincy\",\"con_features\":1152921504606846975,\"remote_host\":\"node3\",\"open\":true}]\n"
	sessions = parseClientSessions(tellOutput)
	require.Len(t, sessions, 3)
	assert.Equal(t, "client.admin", sessions[0].EntityName)
	assert.Equal(t, "client.cinder", sessions[2].EntityName)
	assert.False(t, ClientSupportsKeyType(sessions[2], "aes256k"))

	// The {response: [...]} per-monitor wrapper shape also parses.
	sessions = parseClientSessions(`[{"response": [{"name": "client.rgw", "entity_name": "client.rgw", "con_features_release": "squid", "con_features": 1, "remote_host": "node1", "open": true}]}]`)
	require.Len(t, sessions, 1)
	assert.Equal(t, "client.rgw", sessions[0].EntityName)

	// socket_addr.addr (the connection's peer address, always populated by
	// the mon) is captured and normalized to the bare IP: the uptake check
	// ties a fresh session to the member its daemon runs on.
	sessions = parseClientSessions(`[{"name": "client.rgw", "entity_name": "client.rgw", "open": true, "authenticated": true, "global_id": 42, "socket_addr": {"type": "v2", "addr": "192.0.2.10:0", "nonce": 7}}]`)
	require.Len(t, sessions, 1)
	assert.Equal(t, "192.0.2.10", sessions[0].SourceAddr)
	// A missing or unparsable socket_addr normalizes to empty (matches no
	// local address, failing closed).
	sessions = parseClientSessions(`[{"name": "client.rgw", "entity_name": "client.rgw", "open": true, "authenticated": true, "global_id": 42}]`)
	require.Len(t, sessions, 1)
	assert.Equal(t, "", sessions[0].SourceAddr)
}

func TestResolveTargetKeyType(t *testing.T) {
	// Explicit requested type
	resolved, err := ResolveTargetKeyType(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, "aes256k", resolved)

	// Fallback to cluster preferred cipher
	origGetMonCiphers := getMonCiphersFunc
	defer func() { getMonCiphersFunc = origGetMonCiphers }()

	getMonCiphersFunc = func(ctx context.Context) (MonCiphers, error) {
		return MonCiphers{AuthPreferredCipher: "aes"}, nil
	}
	resolved, err = ResolveTargetKeyType(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, "aes", resolved)

	// A monmap without cipher fields (a release too old for aes256k): the
	// default must be explicit, not a hard-coded guess at aes256k.
	getMonCiphersFunc = func(ctx context.Context) (MonCiphers, error) {
		return MonCiphers{}, nil
	}
	_, err = ResolveTargetKeyType(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "specify --key-type")
}

func TestCheckAuthRotationReadiness(t *testing.T) {
	origCipherCompat := checkCipherCompatibilityFunc
	origMonQuorum := checkMonQuorumReadyFunc
	origMembersReachable := checkClusterMembersReachableFunc
	defer func() {
		checkCipherCompatibilityFunc = origCipherCompat
		checkMonQuorumReadyFunc = origMonQuorum
		checkClusterMembersReachableFunc = origMembersReachable
	}()

	// 1. Success case
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error { return nil }
	checkMonQuorumReadyFunc = func(ctx context.Context) error { return nil }
	checkClusterMembersReachableFunc = func(ctx context.Context, s interfaces.StateInterface) error { return nil }

	err := CheckAuthRotationReadiness(context.Background(), nil, "aes256k")
	require.NoError(t, err)

	// 2. Incompatible cipher failure
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		return fmt.Errorf("incompatible")
	}
	err = CheckAuthRotationReadiness(context.Background(), nil, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cipher compatibility check failed")

	// 3. Monitor quorum failure
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error { return nil }
	checkMonQuorumReadyFunc = func(ctx context.Context) error {
		return fmt.Errorf("mon.b is out of quorum")
	}
	err = CheckAuthRotationReadiness(context.Background(), nil, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "monitor quorum check failed")

	// 4. Cluster member reachability failure
	checkMonQuorumReadyFunc = func(ctx context.Context) error { return nil }
	checkClusterMembersReachableFunc = func(ctx context.Context, s interfaces.StateInterface) error {
		return fmt.Errorf("node-b unreachable")
	}
	err = CheckAuthRotationReadiness(context.Background(), nil, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cluster member reachability check failed")
}

func TestCheckCipherCompatibilityAndQuorum(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	// Unsupported key type
	err := checkCipherCompatibility(context.Background(), "bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported key type")

	// aes is always supported
	err = checkCipherCompatibility(context.Background(), "aes")
	require.NoError(t, err)

	// aes256k with monitors advertising the cephx_auth_aes256k feature and every
	// daemon on a supporting release.
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "feature", "ls", "-f", "json").
		Return(`{"persistent": [{"features": "0x...", "names": ["cephx_auth_aes256k"]}]}`, nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "versions", "-f", "json").
		Return(`{"mon": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 1}, "osd": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 3}}`, nil).Once()
	err = checkCipherCompatibility(context.Background(), "aes256k")
	require.NoError(t, err)

	// aes256k with monitors lacking the cephx_auth_aes256k feature: point
	// releases share their major with versions that cannot mint the cipher,
	// so min_mon_release alone cannot tell support apart.
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "feature", "ls", "-f", "json").
		Return(`{"persistent": [{"features": "0x...", "names": ["luminous"]}]}`, nil).Once()
	err = checkCipherCompatibility(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cephx_auth_aes256k")

	// Mon quorum check: mon.b is out of quorum
	// mon dump
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "dump", "-f", "json").
		Return(`{"mons": [{"name": "mon.a"}, {"name": "mon.b"}]}`, nil).Once()
	// mon stat
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "stat", "-f", "json").
		Return(`{"quorum": [{"name": "mon.a"}]}`, nil).Once()
	err = checkMonQuorumReady(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of quorum")

	// Mon quorum check: all in quorum
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "dump", "-f", "json").
		Return(`{"mons": [{"name": "mon.a"}, {"name": "mon.b"}]}`, nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "stat", "-f", "json").
		Return(`{"quorum": [{"name": "mon.a"}, {"name": "mon.b"}]}`, nil).Once()
	err = checkMonQuorumReady(context.Background())
	require.NoError(t, err)
}

func TestPrepareAuthRotation(t *testing.T) {
	origGetMonCiphers := getMonCiphersFunc
	origSetAllowed := setMonAllowedCiphersFunc
	origSetPreferred := setMonPreferredCipherFunc
	origGetAllowInsecure := getMonAllowInsecureKeyFunc
	defer func() {
		getMonCiphersFunc = origGetMonCiphers
		setMonAllowedCiphersFunc = origSetAllowed
		setMonPreferredCipherFunc = origSetPreferred
		getMonAllowInsecureKeyFunc = origGetAllowInsecure
	}()

	// 1. Initial migration: aes -> aes256k
	allowedCalls := 0
	preferredCalls := 0

	allowInsecure := true
	stateCiphers := MonCiphers{
		AuthAllowedCiphers:  []string{"aes"},
		AuthPreferredCipher: "aes",
		AuthServiceCipher:   "aes",
	}

	getMonCiphersFunc = func(ctx context.Context) (MonCiphers, error) {
		return stateCiphers, nil
	}
	setMonAllowedCiphersFunc = func(ctx context.Context, ciphers []string) error {
		allowedCalls++
		stateCiphers.AuthAllowedCiphers = ciphers
		return nil
	}
	setMonPreferredCipherFunc = func(ctx context.Context, cipher string) error {
		preferredCalls++
		stateCiphers.AuthPreferredCipher = cipher
		return nil
	}
	getMonAllowInsecureKeyFunc = func(ctx context.Context) (bool, error) {
		return allowInsecure, nil
	}

	err := PrepareAuthRotation(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, allowedCalls)
	assert.Equal(t, 1, preferredCalls)
	assert.Equal(t, []string{"aes", "aes256k"}, stateCiphers.AuthAllowedCiphers)
	assert.Equal(t, "aes256k", stateCiphers.AuthPreferredCipher)

	// 2. Routine same-type renewal: already has aes256k
	err = PrepareAuthRotation(context.Background(), "aes256k")
	require.NoError(t, err)
	// Should not have made any more calls
	assert.Equal(t, 1, allowedCalls)
	assert.Equal(t, 1, preferredCalls)

	// 3. Rotating back to aes on a hardened cluster (aes256k-only, insecure
	//    key creation disabled): refused before any mon state changes, so no
	//    partial application can leave the cluster weaker or wedge the
	//    record against an aes256k resume.
	allowedCalls = 0
	preferredCalls = 0
	stateCiphers = MonCiphers{
		AuthAllowedCiphers:  []string{"aes256k"},
		AuthPreferredCipher: "aes256k",
	}
	allowInsecure = false
	err = PrepareAuthRotation(context.Background(), "aes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "insecure and not allowed")
	assert.Equal(t, 0, allowedCalls)
	assert.Equal(t, 0, preferredCalls)

	// 4. aes already allowed but mon_auth_allow_insecure_key explicitly
	//    false: still refused (the EPERM/policy case).
	stateCiphers = MonCiphers{
		AuthAllowedCiphers:  []string{"aes", "aes256k"},
		AuthPreferredCipher: "aes256k",
	}
	err = PrepareAuthRotation(context.Background(), "aes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mon_auth_allow_insecure_key is false")
	assert.Equal(t, 0, allowedCalls)
	assert.Equal(t, 0, preferredCalls)

	// 5. Never-migrated cluster (aes allowed, insecure key creation
	//    permissive): rotating to aes is legitimate and changes nothing.
	allowInsecure = true
	stateCiphers = MonCiphers{
		AuthAllowedCiphers:  []string{"aes"},
		AuthPreferredCipher: "aes",
	}
	err = PrepareAuthRotation(context.Background(), "aes")
	require.NoError(t, err)
	assert.Equal(t, 0, allowedCalls)
	assert.Equal(t, 0, preferredCalls)
}

func TestGetMonAllowInsecureKey(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	r.On("RunCommandContext", mock.Anything, "ceph", "config", "get", "mon", "mon_auth_allow_insecure_key", "-f", "json").
		Return(`"false"`, nil).Once()
	allowed, err := GetMonAllowInsecureKey(context.Background())
	require.NoError(t, err)
	assert.False(t, allowed)

	r.On("RunCommandContext", mock.Anything, "ceph", "config", "get", "mon", "mon_auth_allow_insecure_key", "-f", "json").
		Return("true", nil).Once()
	allowed, err = GetMonAllowInsecureKey(context.Background())
	require.NoError(t, err)
	assert.True(t, allowed)

	r.On("RunCommandContext", mock.Anything, "ceph", "config", "get", "mon", "mon_auth_allow_insecure_key", "-f", "json").
		Return("", fmt.Errorf("mon unreachable")).Once()
	_, err = GetMonAllowInsecureKey(context.Background())
	require.Error(t, err)
}

func TestRotateMonKeyAuth(t *testing.T) {
	origRotate := rotateEntityKeyFunc
	defer func() { rotateEntityKeyFunc = origRotate }()

	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		assert.Equal(t, "mon.", entity)
		assert.Equal(t, "aes256k", keyType)
		return "[mon.]\n\tkey = AQB...==\n", nil
	}

	keyring, err := RotateMonKeyAuth(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Contains(t, keyring, "key = AQB")

	// Empty output is an error.
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		return "", nil
	}
	_, err = RotateMonKeyAuth(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty")
}

func TestDeployMonKeyringAndRestart(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)

	origRestart := snapRestartFunc
	origQuorumWait := waitForMonQuorumFunc
	defer func() {
		snapRestartFunc = origRestart
		waitForMonQuorumFunc = origQuorumWait
	}()

	restarted := false
	quorumWaited := false
	snapRestartFunc = func(service string, isReload bool) error {
		assert.Equal(t, "mon", service)
		restarted = true
		return nil
	}
	waitForMonQuorumFunc = func(ctx context.Context, monName string, timeout time.Duration) error {
		assert.Equal(t, "node-a", monName)
		quorumWaited = true
		return nil
	}

	// 1. Member runs a mon: keyring written, restarted, quorum verified.
	monDataDir := filepath.Join(tmpDir, "data", "mon", "ceph-node-a")
	require.NoError(t, os.MkdirAll(monDataDir, 0700))

	restartedFlag, err := deployMonKeyringAndRestart(context.Background(), "node-a", "[mon.]\n\tkey = MONKEY==\n")
	require.NoError(t, err)
	assert.True(t, restartedFlag)
	assert.True(t, restarted)
	assert.True(t, quorumWaited)

	content, err := os.ReadFile(filepath.Join(monDataDir, "keyring"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "MONKEY")

	// 2. Member runs no mon: no restart, no error.
	restarted = false
	quorumWaited = false
	restartedFlag, err = deployMonKeyringAndRestart(context.Background(), "node-b", "[mon.]\n\tkey = MONKEY==\n")
	require.NoError(t, err)
	assert.False(t, restartedFlag)
	assert.False(t, restarted)
	assert.False(t, quorumWaited)
}

func TestRotateLocalMGRKey(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)

	origRotate := rotateEntityKeyFunc
	origStop := snapStopFunc
	origStart := snapStartFunc
	origMGRWait := waitForMGRReadyFunc
	defer func() {
		rotateEntityKeyFunc = origRotate
		snapStopFunc = origStop
		snapStartFunc = origStart
		waitForMGRReadyFunc = origMGRWait
	}()

	stopped := false
	started := false
	verified := false

	snapStopFunc = func(service string, disable bool) error {
		if service == "mgr" {
			stopped = true
		}
		return nil
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		assert.Equal(t, "mgr.node-a", entity)
		assert.True(t, stopped)
		return "[mgr.node-a]\n\tkey = MGRKEY==\n", nil
	}
	snapStartFunc = func(service string, enable bool) error {
		if service == "mgr" {
			started = true
		}
		return nil
	}
	waitForMGRReadyFunc = func(ctx context.Context, mgrName string, timeout time.Duration) error {
		assert.Equal(t, "node-a", mgrName)
		verified = true
		return nil
	}

	err := RotateLocalMGRKey(context.Background(), "aes256k", "node-a")
	require.NoError(t, err)
	assert.True(t, stopped)
	assert.True(t, started)
	assert.True(t, verified)

	content, err := os.ReadFile(filepath.Join(tmpDir, "data", "mgr", "ceph-node-a", "keyring"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "MGRKEY")

	// Failure case: rotation error restarts the daemon best-effort and still returns the error.
	startCalls := 0
	started = false
	snapStartFunc = func(service string, enable bool) error {
		if service == "mgr" {
			startCalls++
			started = true
		}
		return nil
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		return "", fmt.Errorf("auth rotate failed")
	}
	err = RotateLocalMGRKey(context.Background(), "aes256k", "node-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to rotate mgr.node-a key")
	assert.True(t, started, "daemon must be restarted on failure")
	assert.Equal(t, 1, startCalls)

	// Failure case: restart itself fails is logged, not masked.
	startCalls = 0
	snapStartFunc = func(service string, enable bool) error {
		startCalls++
		return fmt.Errorf("snapctl start failed")
	}
	err = RotateLocalMGRKey(context.Background(), "aes256k", "node-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to rotate mgr.node-a key")
	assert.Equal(t, 1, startCalls)

	// Failure case: a failed stop must abort before the key is rotated. The
	// still-running daemon keeps the old (still active) key, so nothing is
	// rotated underneath it and it keeps working; the best-effort deferred
	// start is a no-op on a live daemon.
	keyRotated := false
	snapStopFunc = func(service string, disable bool) error {
		return fmt.Errorf("snapctl stop failed")
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		keyRotated = true
		return "[mgr.node-a]\n\tkey = MGRKEY==\n", nil
	}
	snapStartFunc = func(service string, enable bool) error {
		started = true
		return nil
	}
	err = RotateLocalMGRKey(context.Background(), "aes256k", "node-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to stop mgr.node-a before rotating its key")
	assert.False(t, keyRotated, "the key must not be rotated when the daemon could not be stopped")
	assert.True(t, started, "the best-effort deferred start must still run on the failure path")
}

func TestRotateLocalMDSKey(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)

	origRotate := rotateEntityKeyFunc
	origStop := snapStopFunc
	origStart := snapStartFunc
	origMDSWait := waitForMDSReadyFunc
	defer func() {
		rotateEntityKeyFunc = origRotate
		snapStopFunc = origStop
		snapStartFunc = origStart
		waitForMDSReadyFunc = origMDSWait
	}()

	stopped := false
	started := false
	verified := false

	snapStopFunc = func(service string, disable bool) error {
		if service == "mds" {
			stopped = true
		}
		return nil
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		assert.Equal(t, "mds.node-a", entity)
		assert.True(t, stopped)
		return "[mds.node-a]\n\tkey = MDSKEY==\n", nil
	}
	snapStartFunc = func(service string, enable bool) error {
		if service == "mds" {
			started = true
		}
		return nil
	}
	waitForMDSReadyFunc = func(ctx context.Context, mdsName string, timeout time.Duration) error {
		assert.Equal(t, "node-a", mdsName)
		verified = true
		return nil
	}

	err := RotateLocalMDSKey(context.Background(), "aes256k", "node-a")
	require.NoError(t, err)
	assert.True(t, stopped)
	assert.True(t, started)
	assert.True(t, verified)

	// Failure case: rotation error restarts the daemon best-effort and still returns the error.
	startCalls := 0
	started = false
	snapStartFunc = func(service string, enable bool) error {
		if service == "mds" {
			startCalls++
			started = true
		}
		return nil
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		return "", fmt.Errorf("auth rotate failed")
	}
	err = RotateLocalMDSKey(context.Background(), "aes256k", "node-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to rotate mds.node-a key")
	assert.True(t, started, "daemon must be restarted on failure")
	assert.Equal(t, 1, startCalls)

	// Failure case: a failed stop must abort before the key is rotated, so
	// nothing is rotated underneath the still-running daemon.
	keyRotated := false
	snapStopFunc = func(service string, disable bool) error {
		return fmt.Errorf("snapctl stop failed")
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		keyRotated = true
		return "[mds.node-a]\n\tkey = MDSKEY==\n", nil
	}
	snapStartFunc = func(service string, enable bool) error {
		started = true
		return nil
	}
	err = RotateLocalMDSKey(context.Background(), "aes256k", "node-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to stop mds.node-a before rotating its key")
	assert.False(t, keyRotated, "the key must not be rotated when the daemon could not be stopped")
	assert.True(t, started, "the best-effort deferred start must still run on the failure path")
}

func TestGetLocalOSDIDs(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)

	osdRoot := filepath.Join(tmpDir, "data", "osd")
	for _, dir := range []string{"ceph-0", "ceph-2", "ceph-10"} {
		require.NoError(t, os.MkdirAll(filepath.Join(osdRoot, dir, "ready"), 0700))
	}
	// No ready marker: the osd service never spawns it.
	require.NoError(t, os.MkdirAll(filepath.Join(osdRoot, "ceph-3"), 0700))
	// Not an OSD dir.
	require.NoError(t, os.MkdirAll(filepath.Join(osdRoot, "junk"), 0700))

	ids, err := getLocalOSDIDs()
	require.NoError(t, err)
	assert.Equal(t, []int64{0, 2, 10}, ids)

	// No osd root at all: empty, no error.
	t.Setenv("SNAP_COMMON", filepath.Join(tmpDir, "other"))
	ids, err = getLocalOSDIDs()
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestRotateLocalOSDKeys(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)

	r := mocks.NewRunner(t)
	common.ProcessExec = r

	origRotate := rotateEntityKeyFunc
	origStop := snapStopFunc
	origStart := snapStartFunc
	origOSDWait := waitForOSDUpFunc
	defer func() {
		rotateEntityKeyFunc = origRotate
		snapStopFunc = origStop
		snapStartFunc = origStart
		waitForOSDUpFunc = origOSDWait
	}()

	// One osd down call covering both OSDs.
	r.On("RunCommandContext", mock.Anything, "ceph", "osd", "down", "0", "2").Return("", nil).Once()
	// The failure-case retry below marks only osd.0 down.
	r.On("RunCommandContext", mock.Anything, "ceph", "osd", "down", "0").Return("", nil).Once()

	stopCount := 0
	startCount := 0
	rotatedEntities := []string{}
	verifiedOSDs := []int64{}

	snapStopFunc = func(service string, disable bool) error {
		assert.Equal(t, "osd", service)
		stopCount++
		return nil
	}
	snapStartFunc = func(service string, enable bool) error {
		assert.Equal(t, "osd", service)
		startCount++
		return nil
	}
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		rotatedEntities = append(rotatedEntities, entity)
		return fmt.Sprintf("[%s]\n\tkey = OSDKEY==\n", entity), nil
	}
	waitForOSDUpFunc = func(ctx context.Context, osdID int64, timeout time.Duration) error {
		verifiedOSDs = append(verifiedOSDs, osdID)
		return nil
	}

	err := RotateLocalOSDKeys(context.Background(), "aes256k", []int64{0, 2})
	require.NoError(t, err)

	// Single stop/start for the whole batch.
	assert.Equal(t, 1, stopCount)
	assert.Equal(t, 1, startCount)
	assert.Equal(t, []string{"osd.0", "osd.2"}, rotatedEntities)
	assert.Equal(t, []int64{0, 2}, verifiedOSDs)

	// Keyrings written on this member for both OSDs.
	for _, id := range []int64{0, 2} {
		content, err := os.ReadFile(filepath.Join(tmpDir, "data", "osd", fmt.Sprintf("ceph-%d", id), "keyring"))
		require.NoError(t, err)
		assert.Contains(t, string(content), "OSDKEY")
	}

	// Failure case: rotate failure after stop propagates, and the service is
	// restarted best-effort so the OSDs are not left stopped.
	stopCount = 0
	startCount = 0
	rotateEntityKeyFunc = func(ctx context.Context, entity string, keyType string) (string, error) {
		return "", fmt.Errorf("auth rotate failed")
	}
	err = RotateLocalOSDKeys(context.Background(), "aes256k", []int64{0})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to rotate osd.0 key")
	assert.Equal(t, 1, stopCount)
	assert.Equal(t, 1, startCount, "osd service must be restarted on failure")
}

func TestRotateMemberDaemons(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)

	origDeploy := deployMonKeyringAndRestartFunc
	origMGR := rotateLocalMGRKeyFunc
	origOSD := rotateLocalOSDKeysFunc
	origMDS := rotateLocalMDSKeyFunc
	defer func() {
		deployMonKeyringAndRestartFunc = origDeploy
		rotateLocalMGRKeyFunc = origMGR
		rotateLocalOSDKeysFunc = origOSD
		rotateLocalMDSKeyFunc = origMDS
	}()

	// Local layout: mon + mgr + one OSD, no mds.
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "data", "mon", "ceph-node-a"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "data", "mgr", "ceph-node-a"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "data", "osd", "ceph-0", "ready"), 0700))

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a"}}

	deployCalled := false
	mgrRotated := false
	mdsRotated := false
	osdIDsSeen := []int64{}

	deployMonKeyringAndRestartFunc = func(ctx context.Context, hostname string, monKeyring string) (bool, error) {
		deployCalled = true
		assert.Equal(t, "node-a", hostname)
		assert.Equal(t, "[mon.]\n\tkey = MONKEY==\n", monKeyring)
		return true, nil
	}
	rotateLocalMGRKeyFunc = func(ctx context.Context, keyType string, hostname string) error {
		mgrRotated = true
		assert.Equal(t, "aes256k", keyType)
		return nil
	}
	rotateLocalOSDKeysFunc = func(ctx context.Context, keyType string, osdIDs []int64) error {
		osdIDsSeen = osdIDs
		return nil
	}
	rotateLocalMDSKeyFunc = func(ctx context.Context, keyType string, hostname string) error {
		mdsRotated = true
		return nil
	}

	summary, err := RotateMemberDaemons(context.Background(), state, "aes256k", "[mon.]\n\tkey = MONKEY==\n")
	require.NoError(t, err)
	assert.True(t, deployCalled)
	assert.True(t, summary.MonRestarted)
	assert.True(t, mgrRotated)
	assert.Equal(t, []int64{0}, osdIDsSeen)
	assert.Equal(t, summary.RotatedOSDs, []int64{0})
	assert.False(t, mdsRotated)
	assert.Empty(t, summary.RotatedMDSs)
	assert.Equal(t, "node-a", summary.Hostname)

	// Failure in the local mgr phase propagates.
	rotateLocalMGRKeyFunc = func(ctx context.Context, keyType string, hostname string) error {
		return fmt.Errorf("mgr start failed")
	}
	_, err = RotateMemberDaemons(context.Background(), state, "aes256k", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to rotate local mgr key")

	// Empty monKeyring skips the mon phase entirely.
	deployCalled = false
	rotateLocalMGRKeyFunc = func(ctx context.Context, keyType string, hostname string) error {
		return nil
	}
	_, err = RotateMemberDaemons(context.Background(), state, "aes256k", "")
	require.NoError(t, err)
	assert.False(t, deployCalled)
}

func TestRotateDaemonsCoordinator(t *testing.T) {
	origRotateMon := rotateMonKeyAuthFunc
	origSend := sendMemberAuthRotateFunc
	origMember := rotateMemberDaemonsFunc
	origGetKeyring := getEntityKeyringFunc
	defer func() {
		rotateMonKeyAuthFunc = origRotateMon
		sendMemberAuthRotateFunc = origSend
		rotateMemberDaemonsFunc = origMember
		getEntityKeyringFunc = origGetKeyring
	}()

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a"}}

	monKeyringRotated := false
	monKeyringFetched := false
	fanOutRequests := []types.MemberAuthRotateRequest{}
	memberCalls := []string{}

	rotateMonKeyAuthFunc = func(ctx context.Context, keyType string) (string, error) {
		monKeyringRotated = true
		assert.Equal(t, "aes256k", keyType)
		return "[mon.]\n\tkey = MONKEY==\n", nil
	}
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		monKeyringFetched = true
		assert.Equal(t, "mon.", entity)
		return "[mon.]\n\tkey = MONKEY==\n", nil
	}
	sendMemberAuthRotateFunc = func(ctx context.Context, s mcTypes.State, req types.MemberAuthRotateRequest, onMemberCompleted func(string)) ([]string, error) {
		fanOutRequests = append(fanOutRequests, req)
		return []string{"node-b"}, nil
	}
	rotateMemberDaemonsFunc = func(ctx context.Context, s interfaces.StateInterface, keyType string, monKeyring string) (*MemberRotationSummary, error) {
		memberCalls = append(memberCalls, monKeyring)
		return &MemberRotationSummary{Hostname: "node-a"}, nil
	}

	// 1. Success: mon. rotated exactly once, fan-out carries the shared keyring
	//    and the skip list, local member handler receives the same keyring, and
	//    progress records both members.
	progress := &AuthRotationProgress{}
	err := RotateDaemons(context.Background(), state, "aes256k", progress, nil)
	require.NoError(t, err)
	assert.True(t, monKeyringRotated)
	assert.False(t, monKeyringFetched)
	require.Len(t, fanOutRequests, 1)
	assert.Equal(t, "aes256k", fanOutRequests[0].KeyType)
	assert.Equal(t, "[mon.]\n\tkey = MONKEY==\n", fanOutRequests[0].MonKeyring)
	assert.Empty(t, fanOutRequests[0].Skip)
	assert.Equal(t, []string{"[mon.]\n\tkey = MONKEY==\n"}, memberCalls)
	assert.True(t, progress.MonRotated)
	assert.Equal(t, []string{"node-b", "node-a"}, progress.RotatedMembers)

	// 2. Mon rotation failure aborts before any fan-out.
	monKeyringRotated = false
	fanOutRequests = nil
	rotateMonKeyAuthFunc = func(ctx context.Context, keyType string) (string, error) {
		return "", fmt.Errorf("mon rotate failed")
	}
	err = RotateDaemons(context.Background(), state, "aes256k", &AuthRotationProgress{}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "monitor key rotation failed")
	assert.Empty(t, fanOutRequests)

	// 3. Remote member failure aborts before local rotation, but the members
	//    that completed before the failure are recorded in progress.
	rotateMonKeyAuthFunc = func(ctx context.Context, keyType string) (string, error) {
		return "[mon.]\n\tkey = MONKEY==\n", nil
	}
	sendMemberAuthRotateFunc = func(ctx context.Context, s mcTypes.State, req types.MemberAuthRotateRequest, onMemberCompleted func(string)) ([]string, error) {
		return []string{"node-b"}, fmt.Errorf("member unreachable")
	}
	memberCalls = nil
	progress = &AuthRotationProgress{}
	err = RotateDaemons(context.Background(), state, "aes256k", progress, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "remote member daemon rotation failed")
	assert.Empty(t, memberCalls)
	assert.Equal(t, []string{"node-b"}, progress.RotatedMembers)

	// 4. Resume: the mon. key is fetched instead of rotated, already-rotated
	//    members are skipped via the request, and the coordinator's own
	//    rotation is skipped because its name is recorded.
	monKeyringRotated = false
	fanOutRequests = nil
	memberCalls = nil
	sendMemberAuthRotateFunc = func(ctx context.Context, s mcTypes.State, req types.MemberAuthRotateRequest, onMemberCompleted func(string)) ([]string, error) {
		fanOutRequests = append(fanOutRequests, req)
		return []string{}, nil
	}
	progress = &AuthRotationProgress{MonRotated: true, RotatedMembers: []string{"node-b", "node-a"}}
	err = RotateDaemons(context.Background(), state, "aes256k", progress, nil)
	require.NoError(t, err)
	assert.False(t, monKeyringRotated)
	assert.True(t, monKeyringFetched)
	require.Len(t, fanOutRequests, 1)
	assert.Equal(t, []string{"node-b", "node-a"}, fanOutRequests[0].Skip)
	assert.Empty(t, memberCalls, "coordinator's own rotation must be skipped on resume")
}

func TestActivateAndCheck(t *testing.T) {
	origHealth := getAuthHealthWarningsFunc
	defer func() {
		getAuthHealthWarningsFunc = origHealth
	}()

	// 1. Warnings cleared: the stage passes for either target.
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureServiceKeyType: false}, nil
	}
	err := ActivateAndCheck(context.Background(), "aes256k")
	require.NoError(t, err)
	err = ActivateAndCheck(context.Background(), "aes")
	require.NoError(t, err)

	// 2. AUTH_INSECURE_SERVICE_KEY_TYPE remaining active fails an aes256k run:
	//    a service daemon kept an insecure key.
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureServiceKeyType: true, InsecureServiceDetails: []string{"entity osd.1 using insecure key type: aes"}}, nil
	}
	err = ActivateAndCheck(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH_INSECURE_SERVICE_KEY_TYPE remains active")

	// 3. The same warning is the EXPECTED state of an aes run on a cluster
	//    whose auth_service_cipher still requires aes256k: the service keys
	//    were just rotated to aes and only the next stage switches the
	//    required cipher. The stage must not fail an authorized legacy run
	//    after the keys already changed (the reviewer scenario).
	err = ActivateAndCheck(context.Background(), "aes")
	require.NoError(t, err, "an aes target legitimately raises AUTH_INSECURE_SERVICE_KEY_TYPE until auth_service_cipher switches")
}

func TestSwitchServiceAuthentication(t *testing.T) {
	origGetCiphers := getMonCiphersFunc
	origSetService := setMonServiceCipherFunc
	origHealth := getAuthHealthWarningsFunc
	origPollTimeout := authHealthPollTimeout
	origPollInterval := authHealthPollInterval
	defer func() {
		getMonCiphersFunc = origGetCiphers
		setMonServiceCipherFunc = origSetService
		getAuthHealthWarningsFunc = origHealth
		authHealthPollTimeout = origPollTimeout
		authHealthPollInterval = origPollInterval
	}()
	// The health warning is only recomputed on the AuthMonitor's tick; keep
	// the poll budget tiny for the failure and stale-read cases below.
	authHealthPollTimeout = 200 * time.Millisecond
	authHealthPollInterval = time.Millisecond

	currentCiphers := MonCiphers{
		AuthServiceCipher: "aes",
	}
	setCalls := 0

	getMonCiphersFunc = func(ctx context.Context) (MonCiphers, error) {
		return currentCiphers, nil
	}
	setMonServiceCipherFunc = func(ctx context.Context, cipher string) error {
		setCalls++
		currentCiphers.AuthServiceCipher = cipher
		return nil
	}
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureServiceTickets: false}, nil
	}

	// 1. Success case: switches to aes256k
	err := SwitchServiceAuthentication(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, setCalls)
	assert.Equal(t, "aes256k", currentCiphers.AuthServiceCipher)

	// 2. Already satisfied: doesn't set again
	err = SwitchServiceAuthentication(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, setCalls)

	// 3. Health check warning remains active (poll exhausts its budget)
	currentCiphers.AuthServiceCipher = "aes"
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureServiceTickets: true}, nil
	}
	err = SwitchServiceAuthentication(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH_INSECURE_SERVICE_TICKETS warning remains active")

	// 4. Stale read right after the change: the warning is still reported on
	//    the first polls (AuthMonitor recomputes it on its tick, not at
	//    'mon set' time) and clears afterwards — the stage must wait for the
	//    recompute rather than failing on the stale read.
	currentCiphers.AuthServiceCipher = "aes"
	healthCalls := 0
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		healthCalls++
		return AuthHealthWarnings{InsecureServiceTickets: healthCalls < 3}, nil
	}
	err = SwitchServiceAuthentication(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 3, healthCalls)
}

func TestPreventNewInsecureKeys(t *testing.T) {
	origSetInsecure := setMonAllowInsecureKeyFunc
	origHealth := getAuthHealthWarningsFunc
	origPollTimeout := authHealthPollTimeout
	origPollInterval := authHealthPollInterval
	defer func() {
		setMonAllowInsecureKeyFunc = origSetInsecure
		getAuthHealthWarningsFunc = origHealth
		authHealthPollTimeout = origPollTimeout
		authHealthPollInterval = origPollInterval
	}()
	authHealthPollTimeout = 200 * time.Millisecond
	authHealthPollInterval = time.Millisecond

	setCalls := 0
	setMonAllowInsecureKeyFunc = func(ctx context.Context, allow bool) error {
		setCalls++
		assert.False(t, allow)
		return nil
	}
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureKeysCreatable: false}, nil
	}

	// 1. Success for aes256k
	err := PreventNewInsecureKeys(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, setCalls)

	// 2. Non-aes256k (e.g. aes) is a no-op
	err = PreventNewInsecureKeys(context.Background(), "aes")
	require.NoError(t, err)
	assert.Equal(t, 1, setCalls) // No additional calls

	// 3. Health check remains active (poll exhausts its budget)
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureKeysCreatable: true}, nil
	}
	err = PreventNewInsecureKeys(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH_INSECURE_KEYS_CREATABLE warning remains active")

	// 4. Stale read right after the config change, clearing on a later poll.
	setCalls = 0
	healthCalls := 0
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		healthCalls++
		return AuthHealthWarnings{InsecureKeysCreatable: healthCalls < 3}, nil
	}
	err = PreventNewInsecureKeys(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 3, healthCalls)
}

func TestParseKeyringData(t *testing.T) {
	keyringSample := `
[client.admin]
	key = AQB...12345==
	caps mds = "allow *"
	caps mon = "allow *"
	caps osd = "allow *"
`
	secret, err := ParseKeyringData(keyringSample)
	require.NoError(t, err)
	assert.Equal(t, "AQB...12345==", secret)

	// No key
	_, err = ParseKeyringData("[client.none]\n\tcaps mon = \"allow *\"\n")
	require.Error(t, err)
}

func TestCreateAndDeleteAdminBackupKey(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	tmpDir := t.TempDir()
	backupName := "client.admin-backup-a1b2c3d4"
	backupPath := filepath.Join(tmpDir, backupName+".keyring")

	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "get-or-create", backupName,
		"mon", "allow *", "osd", "allow *", "mds", "allow *", "mgr", "allow *", "-o", backupPath).
		Run(func(args mock.Arguments) {
			// ceph writes the keyring file as a side effect of the command.
			require.NoError(t, os.WriteFile(backupPath, []byte("x"), 0644))
		}).
		Return("", nil).Once()
	r.On("RunCommandContext", mock.Anything, "ceph", "auth", "del", backupName).
		Return("", nil).Once()

	err := createAdminBackupKey(context.Background(), backupName, backupPath)
	require.NoError(t, err)

	// The durable backup keyring holds a full-caps secret: owner-only.
	info, statErr := os.Stat(backupPath)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())

	err = deleteAdminBackupKey(context.Background(), backupName)
	require.NoError(t, err)
}

func TestVerifyAdminAccess(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r

	r.On("RunCommandContext", mock.Anything, "ceph", "-n", "client.admin", "-k", "/path/to/keyring", "auth", "ls").
		Return("installed auth entries...", nil).Once()

	err := verifyAdminAccess(context.Background(), "client.admin", "/path/to/keyring")
	require.NoError(t, err)

	// Failure case
	r.On("RunCommandContext", mock.Anything, "ceph", "-n", "client.admin", "-k", "/path/to/keyring", "auth", "ls").
		Return("", fmt.Errorf("connection refused")).Once()
	err = verifyAdminAccess(context.Background(), "client.admin", "/path/to/keyring")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to verify access")
}

func TestRotateAdminKeyPipeline(t *testing.T) {
	// Sandbox the snap paths: the backup keyring is durable under the conf
	// dir, so without this the write path would land in system directories.
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))

	origCreateBackup := createAdminBackupKeyFunc
	origVerify := verifyAdminAccessFunc
	origPending := getOrCreatePendingKeyFunc
	origDump := dumpAuthKeysFunc
	origClear := clearPendingKeyFunc
	origCommit := commitPendingKeyFunc
	origUpdateDB := updateAdminKeyringInDBFunc
	origUpdateFiles := updateAdminKeyringFilesFunc
	origDeleteBackup := deleteAdminBackupKeyFunc
	defer func() {
		createAdminBackupKeyFunc = origCreateBackup
		verifyAdminAccessFunc = origVerify
		getOrCreatePendingKeyFunc = origPending
		dumpAuthKeysFunc = origDump
		clearPendingKeyFunc = origClear
		commitPendingKeyFunc = origCommit
		updateAdminKeyringInDBFunc = origUpdateDB
		updateAdminKeyringFilesFunc = origUpdateFiles
		deleteAdminBackupKeyFunc = origDeleteBackup
	}()

	pendingKey := "AQBwZW5kaW5nAQIDBAUGBwgJCgsMDQ4PAA=="
	remintKey := "AQB0cmVtaW50AQIDBAUGBwgJCgsMDQ4PAA=="

	var backupNames []string
	backupDeletedName := ""
	committed := false
	dbUpdatedWith := ""
	filesUpdatedWith := ""
	clearCalls := 0
	pendingCalls := 0
	var verifyCalls []string

	dumpPendingTypes := []string{"aes256k"}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		t := "aes256k"
		if len(dumpPendingTypes) > 0 {
			t = dumpPendingTypes[0]
			dumpPendingTypes = dumpPendingTypes[1:]
		}
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes", PendingKeyType: t},
		}, nil
	}

	setupHappy := func() {
		backupNames = nil
		backupDeletedName = ""
		committed = false
		dbUpdatedWith = ""
		filesUpdatedWith = ""
		clearCalls = 0
		pendingCalls = 0
		verifyCalls = nil
		dumpPendingTypes = []string{"aes256k"}

		createAdminBackupKeyFunc = func(ctx context.Context, backupName string, backupKeyringPath string) error {
			backupNames = append(backupNames, backupName)
			// client.admin-backup is the name the upstream procedure tells
			// operators to create by hand: never touch one of those.
			require.NotEqual(t, "client.admin-backup", backupName)
			assert.True(t, strings.HasPrefix(backupName, "client.admin-backup-"))
			require.NoError(t, os.MkdirAll(filepath.Dir(backupKeyringPath), 0700))
			return os.WriteFile(backupKeyringPath, []byte("x"), 0600)
		}
		deleteAdminBackupKeyFunc = func(ctx context.Context, backupName string) error {
			backupDeletedName = backupName
			return nil
		}
		verifyAdminAccessFunc = func(ctx context.Context, entityName string, keyringPath string) error {
			verifyCalls = append(verifyCalls, entityName)
			return nil
		}
		getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
			pendingCalls++
			assert.Equal(t, "client.admin", entity)
			if pendingCalls == 1 {
				return pendingKey, nil
			}
			return remintKey, nil
		}
		clearPendingKeyFunc = func(ctx context.Context, entity string) error {
			clearCalls++
			return nil
		}
		commitPendingKeyFunc = func(ctx context.Context, entity string) error {
			committed = true
			assert.Equal(t, "client.admin", entity)
			return nil
		}
		updateAdminKeyringInDBFunc = func(ctx context.Context, s interfaces.StateInterface, secretKey string) error {
			dbUpdatedWith = secretKey
			return nil
		}
		updateAdminKeyringFilesFunc = func(ctx context.Context, s interfaces.StateInterface, secretKey string) error {
			filesUpdatedWith = secretKey
			return nil
		}
	}

	// 1. Success: the pending secret is persisted to DB and files BEFORE the
	//    commit makes it active, the backup is verified first and removed
	//    only after the new key verifies.
	setupHappy()
	err := RotateAdminKey(context.Background(), nil, "aes256k")
	require.NoError(t, err)
	require.Len(t, backupNames, 1)
	assert.True(t, committed)
	assert.Equal(t, pendingKey, dbUpdatedWith, "the pending secret must be persisted before it becomes active")
	assert.Equal(t, pendingKey, filesUpdatedWith)
	assert.Equal(t, 0, clearCalls)
	assert.Equal(t, []string{backupNames[0], "client.admin"}, verifyCalls)
	assert.Equal(t, backupNames[0], backupDeletedName)

	// The durable backup keyring was cleaned up with the entity.
	backupPath := filepath.Join(tmpDir, "current", "conf", backupNames[0]+".keyring")
	_, statErr := os.Stat(backupPath)
	assert.True(t, os.IsNotExist(statErr))

	// 2. Run-unique backup names: two runs never share a credential (the mocks
	//    and the name log from case 1 stay installed).
	err = RotateAdminKey(context.Background(), nil, "aes256k")
	require.NoError(t, err)
	require.Len(t, backupNames, 2)
	assert.NotEqual(t, backupNames[0], backupNames[1])

	// 3. Backup verification failure: nothing was changed, the unusable
	//    backup is removed, and no pending key is issued.
	setupHappy()
	verifyAdminAccessFunc = func(ctx context.Context, entityName string, keyringPath string) error {
		verifyCalls = append(verifyCalls, entityName)
		if entityName == backupNames[0] {
			return fmt.Errorf("backup failed")
		}
		return nil
	}
	err = RotateAdminKey(context.Background(), nil, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "admin recovery credential failed verification")
	assert.Equal(t, 0, pendingCalls)
	assert.False(t, committed)
	assert.Equal(t, backupNames[0], backupDeletedName)

	// 4. Failure after the pending key exists (commit fails): the recovery
	//    credential must NOT be removed; the error points at it.
	setupHappy()
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		return fmt.Errorf("commit failed")
	}
	err = RotateAdminKey(context.Background(), nil, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to commit pending key for client.admin")
	assert.Contains(t, err.Error(), backupNames[0])
	assert.Contains(t, err.Error(), ".keyring")
	assert.Empty(t, backupDeletedName, "the recovery credential must survive failures")

	// 5. New admin key verification failure: same recovery guarantee.
	setupHappy()
	verifyAdminAccessFunc = func(ctx context.Context, entityName string, keyringPath string) error {
		verifyCalls = append(verifyCalls, entityName)
		if entityName == "client.admin" {
			return fmt.Errorf("admin failed auth")
		}
		return nil
	}
	err = RotateAdminKey(context.Background(), nil, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "new client.admin key failed verification")
	assert.Contains(t, err.Error(), backupNames[0])
	assert.Empty(t, backupDeletedName)

	// 6. Stale pending key minted on the old cipher: cleared and reminted
	//    before anything is persisted, and the reminted secret is what gets
	//    written and committed.
	setupHappy()
	dumpPendingTypes = []string{"aes", "aes256k"}
	err = RotateAdminKey(context.Background(), nil, "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, clearCalls)
	assert.Equal(t, 2, pendingCalls)
	assert.Equal(t, remintKey, dbUpdatedWith)
	assert.Equal(t, remintKey, filesUpdatedWith)
	assert.True(t, committed)
}

func TestNormalizeAndManagedClient(t *testing.T) {
	assert.Equal(t, "client.admin", NormalizeClientName("admin"))
	assert.Equal(t, "client.admin", NormalizeClientName("client.admin"))
	assert.Equal(t, "client.radosgw.gateway", NormalizeClientName("radosgw.gateway"))

	assert.True(t, IsMicroCephManagedClient("admin"))
	assert.True(t, IsMicroCephManagedClient("client.admin"))
	assert.True(t, IsMicroCephManagedClient("client.radosgw.gateway"))
	assert.True(t, IsMicroCephManagedClient("client.rbd-mirror.node1"))
	assert.True(t, IsMicroCephManagedClient("client.cephfs-mirror.node1"))
	assert.True(t, IsMicroCephManagedClient("client.nfs.foo.node-a"))
	assert.True(t, IsMicroCephManagedClient("client.bootstrap-osd"))
	assert.True(t, IsMicroCephManagedClient("client.bootstrap-rbd-mirror"))

	// The client.bootstrap- prefix is NOT reserved: Ceph lets operators
	// create under it, and their keys are held outside MicroCeph's control.
	assert.False(t, IsMicroCephManagedClient("client.bootstrap-backup"))
	assert.False(t, IsMicroCephManagedClient("client.bootstrap-custom"))

	// Cross-site credentials: the entity exists in this cluster's auth DB, but
	// the key is held by the peer (cluster export) or the remote site's
	// cephfs-mirror (peer bootstrap). Nothing local can distribute a new key.
	assert.False(t, IsMicroCephManagedClient("client.siteb"))
	assert.False(t, IsMicroCephManagedClient("client.fsmir-vol1-rem1"))

	assert.False(t, IsMicroCephManagedClient("client.cinder"))
	assert.False(t, IsMicroCephManagedClient("client.glance"))
	assert.False(t, IsMicroCephManagedClient("client.external"))
	// The dash form is not an NFS Ganesha client of ours.
	assert.False(t, IsMicroCephManagedClient("client.nfs-ganesha"))
}

// TestManagedClientWithRemoteReplicationDeployed is the regression for the
// remote-keyring misclassification: with two-way replication, cluster export
// creates client.<remote> locally (key held by the peer) and remote import
// writes <remote>.keyring in the conf dir (the remote's key for our identity
// there). The old check classified client.<remote> as managed and, in
// getClientKeyringPaths, wrote its new key over <remote>.keyring — clobbering
// the credential used to reach the remote and retiring the key the peer holds,
// breaking replication in both directions.
func TestManagedClientWithRemoteReplicationDeployed(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))

	confDir := filepath.Join(tmpDir, "current", "conf")
	require.NoError(t, os.MkdirAll(confDir, 0744))
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "siteb.keyring"), []byte("x"), 0600))

	// The export-created peer user is unmanaged even though siteb.keyring
	// exists, and the fsmir peer user is unmanaged: both are reported as
	// unmanaged credentials instead of being rotated.
	assert.False(t, IsMicroCephManagedClient("client.siteb"))
	assert.False(t, IsMicroCephManagedClient("client.fsmir-vol1-rem1"))

	paths, service := getClientKeyringPaths("client.siteb")
	assert.Empty(t, paths)
	assert.Equal(t, "", service)
}

// TestManagedClientWithNFSDeployed is the regression for the blanket ganesha-dir
// check: on a node with NFS enabled every client used to classify as managed.
func TestManagedClientWithNFSDeployed(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))

	ganeshaDir := filepath.Join(tmpDir, "current", "conf", "ganesha")
	require.NoError(t, os.MkdirAll(ganeshaDir, 0744))

	// The NFS Ganesha client of this node is managed.
	assert.True(t, IsMicroCephManagedClient("client.nfs.foo.node-a"))
	// Every other client stays unmanaged even though the ganesha dir exists:
	// with the old check these were all classified managed and, in
	// getClientKeyringPaths, written over ganesha/keyring.
	assert.False(t, IsMicroCephManagedClient("client.cinder"))
	assert.False(t, IsMicroCephManagedClient("client.external-app"))
}

func TestGetClientKeyringPaths(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))

	ganeshaKeyring := filepath.Join(tmpDir, "current", "conf", "ganesha", "keyring")

	// 1. Without a local ganesha keyring, an NFS client has no distribution path
	//    and no associated local service (e.g. an entity belonging to another
	//    host must not restart this node's NFS).
	paths, service := getClientKeyringPaths("client.nfs.foo.node-a")
	assert.Empty(t, paths)
	assert.Equal(t, "", service)

	// 2. With the ganesha keyring present, the NFS client resolves to it.
	require.NoError(t, os.MkdirAll(filepath.Dir(ganeshaKeyring), 0744))
	require.NoError(t, os.WriteFile(ganeshaKeyring, []byte("x"), 0600))
	paths, service = getClientKeyringPaths("client.nfs.foo.node-a")
	assert.Equal(t, []string{ganeshaKeyring}, paths)
	assert.Equal(t, "nfs", service)

	// 3. On the same NFS node, other clients must not be written to the ganesha
	//    keyring.
	paths, service = getClientKeyringPaths("client.cinder")
	assert.Empty(t, paths)
	assert.Equal(t, "", service)

	paths, service = getClientKeyringPaths("client.bootstrap-osd")
	assert.Empty(t, paths)
	assert.Equal(t, "", service)

	// 4. A <remote>.keyring in the conf dir (remote import, two-way
	//    replication) is the remote's credential for reaching it — it must
	//    never resolve as a distribution path for client.<remote>, whose key
	//    is held by the peer.
	remoteKeyring := filepath.Join(tmpDir, "current", "conf", "siteb.keyring")
	require.NoError(t, os.WriteFile(remoteKeyring, []byte("x"), 0600))
	paths, service = getClientKeyringPaths("client.siteb")
	assert.Empty(t, paths)
	assert.Equal(t, "", service)
}

func TestInspectClientSessionAdvisories(t *testing.T) {
	origSessions := getClientSessionsFunc
	defer func() { getClientSessionsFunc = origSessions }()

	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: "client.ok", ConFeaturesRelease: "squid", Open: true, RemoteHost: "node1"},
			{EntityName: "client.legacy", ConFeaturesRelease: "octopus", Open: true, RemoteHost: "node2"},
			{EntityName: "client.closed", ConFeaturesRelease: "octopus", Open: false, RemoteHost: "node3"},
		}, nil
	}

	blockers, err := InspectClientSessionAdvisories(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Len(t, blockers, 1)
	assert.Contains(t, blockers, "client.legacy")
	assert.Contains(t, blockers["client.legacy"], "predates aes256k")
}

func TestConfirmEntitySessionUptake(t *testing.T) {
	origSessions := getClientSessionsFunc
	origTimeout := sessionUptakeTimeout
	origInterval := sessionUptakePollInterval
	defer func() {
		getClientSessionsFunc = origSessions
		sessionUptakeTimeout = origTimeout
		sessionUptakePollInterval = origInterval
	}()
	sessionUptakeTimeout = 300 * time.Millisecond
	sessionUptakePollInterval = time.Millisecond

	entity := "client.radosgw.gateway"
	preReload := map[uint64]bool{4100: true}
	local := map[string]bool{"192.0.2.10": true}

	// 1. A freshly authenticated session (new global ID) from a local
	//    address confirms immediately; the stale pre-reload entry alongside
	//    it does not.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4100, SourceAddr: "192.0.2.10"},
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4101, SourceAddr: "192.0.2.10"},
		}, nil
	}
	require.NoError(t, confirmEntitySessionUptake(context.Background(), entity, preReload, local))

	// 2. Only stale or foreign sessions: never confirms.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4100, SourceAddr: "192.0.2.10"},
			{EntityName: "client.other", Open: true, Authenticated: true, GlobalID: 4200, SourceAddr: "192.0.2.10"},
		}, nil
	}
	err := confirmEntitySessionUptake(context.Background(), entity, preReload, local)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not establish an authenticated session")

	// 2b. The reviewer scenario: the gateways share the entity, and ONLY the
	//     other member's gateway minted a fresh session. Its new global ID
	//     must not confirm THIS member's activation — the source address
	//     ties the session to the member its daemon runs on.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4100, SourceAddr: "192.0.2.10"},
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4101, SourceAddr: "192.0.2.11"},
		}, nil
	}
	err = confirmEntitySessionUptake(context.Background(), entity, preReload, local)
	require.Error(t, err, "a fresh session from another member must not confirm local uptake")
	assert.Contains(t, err.Error(), "from a local address")

	// 2c. A session without a parsable source address fails closed.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4101},
		}, nil
	}
	err = confirmEntitySessionUptake(context.Background(), entity, preReload, local)
	require.Error(t, err)

	// 3. A session that has not completed the cephx handshake
	//    (authenticated=false) proves nothing about credential validity.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: entity, Open: true, Authenticated: false, GlobalID: 4101, SourceAddr: "192.0.2.10"},
		}, nil
	}
	err = confirmEntitySessionUptake(context.Background(), entity, preReload, local)
	require.Error(t, err)

	// 4. A closed session does not count either.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: entity, Open: false, Authenticated: true, GlobalID: 4101, SourceAddr: "192.0.2.10"},
		}, nil
	}
	err = confirmEntitySessionUptake(context.Background(), entity, preReload, local)
	require.Error(t, err)

	// 5. Daemon boot lag: the new session appearing after a few polls still
	//    confirms.
	calls := 0
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		calls++
		if calls < 3 {
			return []ClientSessionInfo{{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4100, SourceAddr: "192.0.2.10"}}, nil
		}
		return []ClientSessionInfo{{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4102, SourceAddr: "192.0.2.10"}}, nil
	}
	require.NoError(t, confirmEntitySessionUptake(context.Background(), entity, preReload, local))
	assert.Equal(t, 3, calls)

	// 6. Transient query errors (mon election blips) are retried.
	calls = 0
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		calls++
		if calls < 2 {
			return nil, fmt.Errorf("mon is electing")
		}
		return []ClientSessionInfo{{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4103, SourceAddr: "192.0.2.10"}}, nil
	}
	require.NoError(t, confirmEntitySessionUptake(context.Background(), entity, preReload, local))

	// 7. Persistent query errors surface the last observation after the
	//    deadline.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return nil, fmt.Errorf("all mons unreachable")
	}
	err = confirmEntitySessionUptake(context.Background(), entity, preReload, local)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session query failed")
}

func TestEntitySessionGlobalIDs(t *testing.T) {
	origSessions := getClientSessionsFunc
	defer func() { getClientSessionsFunc = origSessions }()

	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: "client.radosgw.gateway", Open: true, GlobalID: 4100},
			{EntityName: "client.radosgw.gateway", Open: false, GlobalID: 4090}, // closed: excluded
			{EntityName: "client.other", Open: true, GlobalID: 4200},            // other entity: excluded
			{EntityName: "client.radosgw.gateway", Open: true, GlobalID: 4101},
		}, nil
	}

	ids, err := entitySessionGlobalIDs(context.Background(), "client.radosgw.gateway")
	require.NoError(t, err)
	assert.Equal(t, map[uint64]bool{4100: true, 4101: true}, ids)

	// The entity name is normalized before matching.
	ids, err = entitySessionGlobalIDs(context.Background(), "radosgw.gateway")
	require.NoError(t, err)
	assert.Equal(t, map[uint64]bool{4100: true, 4101: true}, ids)

	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return nil, fmt.Errorf("mon unreachable")
	}
	_, err = entitySessionGlobalIDs(context.Background(), "client.radosgw.gateway")
	require.Error(t, err)
}

func TestRotateSingleClientKey(t *testing.T) {
	// Sandbox the snap paths: getClientKeyringPaths derives both the data and conf
	// locations from the environment, and without them the write path would land
	// in relative directories inside the package source tree.
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))

	origInspect := inspectClientSessionAdvisoriesFunc
	origPending := getOrCreatePendingKeyFunc
	origCommit := commitPendingKeyFunc
	origGetKeyring := getEntityKeyringFunc
	origRestart := snapRestartFunc
	origCheckActive := snapCheckActiveFunc
	origDumpKeys := dumpAuthKeysFunc
	origClear := clearPendingKeyFunc
	origSessions := getClientSessionsFunc
	origUptakeTimeout := sessionUptakeTimeout
	origUptakeInterval := sessionUptakePollInterval
	defer func() {
		inspectClientSessionAdvisoriesFunc = origInspect
		getOrCreatePendingKeyFunc = origPending
		commitPendingKeyFunc = origCommit
		getEntityKeyringFunc = origGetKeyring
		snapRestartFunc = origRestart
		snapCheckActiveFunc = origCheckActive
		dumpAuthKeysFunc = origDumpKeys
		clearPendingKeyFunc = origClear
		getClientSessionsFunc = origSessions
		sessionUptakeTimeout = origUptakeTimeout
		sessionUptakePollInterval = origUptakeInterval
	}()

	// Valid base64 secrets, as a real keyring must carry for ceph-authtool or a
	// daemon to load it.
	oldKey := "AQB0ZXN0b2xka2V5AQIDBAUGBwgJCgsMDQ4PAA=="
	newKey := "AQB0ZXN0bmV3a2V5AQIDBAUGBwgJCgsMDQ4PAA=="
	remintKey := "AQB0ZXN0cmVtaW50AQIDBAUGBwgJCgsMDQ4PAA=="

	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return nil, nil
	}
	// The dump reports the minted pending key's cipher; cases consume the queue in
	// order and fall back to the happy-path value once it is exhausted.
	dumpPendingTypes := []string{"aes256k"}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		t := "aes256k"
		if len(dumpPendingTypes) > 0 {
			t = dumpPendingTypes[0]
			dumpPendingTypes = dumpPendingTypes[1:]
		}
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes", PendingKeyType: t},
		}, nil
	}
	clearCalls := 0
	clearPendingKeyFunc = func(ctx context.Context, entity string) error {
		clearCalls++
		return nil
	}
	pendingCalls := 0
	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		pendingCalls++
		assert.Equal(t, "client.radosgw.gateway", entity)
		// GetOrCreatePendingKey extracts the pending secret from the JSON output;
		// the keyring rendering happens from this secret alone. The remint cases
		// below get a second, different secret on the second call.
		if pendingCalls == 1 {
			return newKey, nil
		}
		return remintKey, nil
	}
	committed := false
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		committed = true
		assert.Equal(t, "client.radosgw.gateway", entity)
		return nil
	}
	// After the commit the pending key is the active key: 'ceph auth get' returns
	// a loadable keyring holding only the new key.
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		assert.True(t, committed, "keyring finalization must run after the commit")
		return fmt.Sprintf("[client.radosgw.gateway]\n\tkey = %s\n\tcaps mon = \"allow rw\"\n\tcaps osd = \"allow rwx\"\n", newKey), nil
	}

	rgwKeyringPath := filepath.Join(tmpDir, "data", "radosgw", "ceph-radosgw.gateway", "keyring")
	restarts := 0
	restartTimeContent := ""
	restartTimeReadErr := error(nil)
	// The monitor session list backs the post-reload uptake confirmation:
	// each successful reload mints a fresh global ID, so the pre-reload
	// snapshot's ID can never confirm uptake (a lingering stale entry). The
	// session comes from one of this member's own addresses: the check ties
	// it to the reloaded daemon, not to another member's gateway sharing
	// the credential.
	origLocalAddrs := localIPAddrsFunc
	defer func() { localIPAddrsFunc = origLocalAddrs }()
	localIPAddrsFunc = func() (map[string]bool, error) {
		return map[string]bool{"192.0.2.10": true}, nil
	}
	sessionGlobalID := uint64(4100)
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		return []ClientSessionInfo{
			{EntityName: "client.radosgw.gateway", Open: true, Authenticated: true, GlobalID: sessionGlobalID, SourceAddr: "192.0.2.10"},
		}, nil
	}
	snapCheckActiveFunc = func(service string) error {
		assert.Equal(t, "rgw", service)
		return nil
	}
	snapRestartFunc = func(service string, isReload bool) error {
		restarts++
		sessionGlobalID++
		assert.Equal(t, "rgw", service)
		// The daemon loads its keyring at this moment: it must already be a
		// loadable keyring whose active key is the pending key. A file holding
		// get-or-create-pending's raw two-key output would be rejected by
		// KeyRing::decode (malformed_input on "pending key") and the daemon
		// would not come back up.
		content, err := os.ReadFile(rgwKeyringPath)
		restartTimeContent = string(content)
		restartTimeReadErr = err
		return nil
	}

	// 1. Success case
	err := RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, pendingCalls)
	assert.True(t, committed)
	assert.Equal(t, 1, restarts)
	require.NoError(t, restartTimeReadErr)

	// The keyring the daemon would have loaded at restart carries the pending
	// key as the active key, with nothing KeyRing::decode would reject.
	parsed, err := ParseKeyring(rgwKeyringPath)
	require.NoError(t, err)
	assert.Equal(t, newKey, parsed)
	assert.NotContains(t, restartTimeContent, "pending")
	assert.NotContains(t, restartTimeContent, oldKey)

	// Feed the final written files back through the keyring parser: the active
	// key must be the committed pending key, with no stale pending entry or
	// retired key left behind.
	for _, p := range []string{
		rgwKeyringPath,
		filepath.Join(tmpDir, "current", "conf", "ceph.client.radosgw.gateway.keyring"),
	} {
		parsed, err := ParseKeyring(p)
		require.NoError(t, err)
		assert.Equal(t, newKey, parsed)

		content, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.NotContains(t, string(content), "pending")
		assert.NotContains(t, string(content), oldKey)
	}

	// 2. Finalization failure surfaces: the commit has happened, so the error must
	//    not be swallowed.
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		return "", fmt.Errorf("auth get failed")
	}
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch committed keyring")

	// 3. Distribution failure aborts before the commit: the old key stays active
	//    and the consumer keeps working on it.
	commitCalls := 0
	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		return newKey, nil
	}
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		commitCalls++
		return nil
	}
	// Make the distribution write fail: point SNAP_COMMON at a regular file so
	// creating the keyring directory underneath it fails.
	t.Setenv("SNAP_COMMON", filepath.Join(tmpDir, "not-a-dir"))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "not-a-dir"), []byte("x"), 0400))

	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to write client keyring")
	assert.Equal(t, 0, commitCalls, "commit must not run when distribution fails")

	// 4. Session advisories do not block a single-client rotation: connection
	//    feature bits cannot show aes256k support, so the rotation proceeds
	//    even with a legacy-release session connected.
	t.Setenv("SNAP_COMMON", tmpDir)
	pendingCalls = 0
	committed = false
	dumpPendingTypes = nil
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return map[string]string{"client.radosgw.gateway": "reports client release octopus"}, nil
	}
	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		pendingCalls++
		assert.Equal(t, "client.radosgw.gateway", entity)
		return newKey, nil
	}
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		committed = true
		return nil
	}
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		assert.True(t, committed, "keyring finalization must run after the commit")
		return fmt.Sprintf("[client.radosgw.gateway]\n\tkey = %s\n", newKey), nil
	}
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, pendingCalls)
	assert.True(t, committed)

	// 5. Stale pending key remediation: get-or-create-pending reuses an
	//    existing pending key regardless of its cipher, so a pending key
	//    minted before the cluster was prepared is cleared and reminted, and
	//    the reminted secret is what gets distributed and finalized.
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return nil, nil
	}
	t.Setenv("SNAP_COMMON", tmpDir)
	pendingCalls = 0
	clearCalls = 0
	dumpPendingTypes = []string{"aes", "aes256k"}
	committed = false
	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		pendingCalls++
		if pendingCalls == 1 {
			return newKey, nil
		}
		return remintKey, nil
	}
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		committed = true
		return nil
	}
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		assert.True(t, committed, "keyring finalization must run after the commit")
		return fmt.Sprintf("[client.radosgw.gateway]\n\tkey = %s\n", remintKey), nil
	}
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.NoError(t, err)
	assert.Equal(t, 1, clearCalls)
	assert.Equal(t, 2, pendingCalls)
	assert.True(t, committed)

	// The distributed and finalized keyrings carry the reminted secret.
	parsed, err = ParseKeyring(rgwKeyringPath)
	require.NoError(t, err)
	assert.Equal(t, remintKey, parsed)

	// 6. Unprepared cluster: the remint still comes back on the old cipher, so
	//    the rotation fails before the commit, leaving the old key active.
	commitCalls = 0
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		commitCalls++
		return nil
	}
	pendingCalls = 0
	clearCalls = 0
	dumpPendingTypes = []string{"aes", "aes"}
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth_preferred_cipher")
	assert.Equal(t, 1, clearCalls)
	assert.Equal(t, 2, pendingCalls)
	assert.Equal(t, 0, commitCalls, "commit must not run when the pending key cipher does not match")

	// 7. Verification failure: an auth dump error aborts before distribution.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return nil, fmt.Errorf("mon unreachable")
	}
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to verify pending key cipher")
	assert.Equal(t, 0, commitCalls, "commit must not run when verification fails")

	// 8. Service reload failure during ACTIVATION: the reload now runs after
	//    the commit by design (withholding the commit does not preserve the
	//    old key — Ceph promotes the pending key on first use), so the
	//    failure must surface while the staged keyring on disk already holds
	//    the new key for the consumer's next successful start.
	pendingCalls = 0
	clearCalls = 0
	commitCalls = 0
	dumpPendingTypes = nil
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		pendingType := "aes256k"
		if len(dumpPendingTypes) > 0 {
			pendingType = dumpPendingTypes[0]
			dumpPendingTypes = dumpPendingTypes[1:]
		}
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes", PendingKeyType: pendingType},
		}, nil
	}
	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		pendingCalls++
		return newKey, nil
	}
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		commitCalls++
		return nil
	}
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		return fmt.Sprintf("[client.radosgw.gateway]\n\tkey = %s\n", newKey), nil
	}
	snapRestartFunc = func(service string, isReload bool) error {
		return fmt.Errorf("snapctl restart failed")
	}
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to activate rotated credential")
	assert.Contains(t, err.Error(), "failed to reload service rgw")
	assert.Equal(t, 1, commitCalls, "activation runs after the commit: withholding it cannot preserve the old key once any consumer used the pending one")
	// The consumer is not left with a revoked credential: the staged keyring
	// on disk carries the new key, so the next successful service start
	// loads it.
	parsed, err = ParseKeyring(rgwKeyringPath)
	require.NoError(t, err)
	assert.Equal(t, newKey, parsed)

	// 9. Uptake check failure during activation: the reload succeeded but
	//    the service is not running afterwards. The commit already happened
	//    and the staged keyring holds the new key; the error must surface
	//    because the live daemon still runs on the old secret until a
	//    successful reload.
	snapRestartFunc = func(service string, isReload bool) error {
		sessionGlobalID++
		return nil
	}
	snapCheckActiveFunc = func(service string) error {
		return fmt.Errorf("rgw service is not active")
	}
	commitCalls = 0
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has not loaded the new credential")
	assert.Equal(t, 1, commitCalls, "activation runs after the commit: withholding it cannot preserve the old key once any consumer used the pending one")

	// 10. Readiness gate: the service reloads and stays active, but no NEW
	//     authenticated session appears (e.g. the daemon loaded a keyring
	//     that cannot authenticate and only its stale session entry
	//     lingers). A process-activity check alone would confirm the
	//     deployment; the session uptake check must fail it instead.
	snapCheckActiveFunc = func(service string) error {
		return nil
	}
	snapRestartFunc = func(service string, isReload bool) error {
		// No new global ID: the reloaded daemon never authenticates.
		return nil
	}
	sessionUptakeTimeout = 200 * time.Millisecond
	sessionUptakePollInterval = 5 * time.Millisecond
	commitCalls = 0
	err = RotateSingleClientKey(context.Background(), nil, "radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "credential uptake")
	assert.Contains(t, err.Error(), "did not establish an authenticated session")
	assert.Equal(t, 1, commitCalls, "activation runs after the commit: the staged keyring on disk carries the new key")
}

func TestRotateManagedClientsPipeline(t *testing.T) {
	origDumpKeys := dumpAuthKeysFunc
	origInspect := inspectClientSessionAdvisoriesFunc
	origRotateSingle := rotateSingleClientKeyFunc
	defer func() {
		dumpAuthKeysFunc = origDumpKeys
		inspectClientSessionAdvisoriesFunc = origInspect
		rotateSingleClientKeyFunc = origRotateSingle
	}()

	rotated := []string{}
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		rotated = append(rotated, clientName)
		return nil
	}

	// 1. Success case: managed clients only, no session blockers
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes256k"}, // Should be skipped (admin handled in step 8)
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.rbd-mirror.node1", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return nil, nil
	}

	res, err := RotateManagedClients(context.Background(), nil, "aes256k", nil, nil)
	require.NoError(t, err)
	assert.False(t, res.HasBlockers)
	assert.Len(t, res.RotatedClients, 2)
	assert.Contains(t, res.RotatedClients, "client.radosgw.gateway")
	assert.Contains(t, res.RotatedClients, "client.rbd-mirror.node1")

	// 2. Unmanaged client present on insecure cipher
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.cinder", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	res, err = RotateManagedClients(context.Background(), nil, "aes256k", nil, nil)
	require.NoError(t, err)
	assert.True(t, res.HasBlockers)
	assert.Equal(t, []string{"client.cinder"}, res.UnmanagedClients)
	assert.Contains(t, res.BlockerMessage, "Unmanaged credentials must be rotated manually")

	// 3. Unmanaged client already has targetKeyType: not a blocker!
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.cinder", EntityType: "client", KeyType: "aes256k"},
		}, nil
	}
	res, err = RotateManagedClients(context.Background(), nil, "aes256k", nil, nil)
	require.NoError(t, err)
	assert.False(t, res.HasBlockers)
	assert.Empty(t, res.UnmanagedClients)

	// 4. Session advisories are advisory only: a connected client reporting a
	//    known-legacy release is logged but the managed rotation proceeds —
	//    connection feature bits cannot show aes256k support (kernel clients
	//    report stale release names), so inferring incompatibility blocked
	//    legitimate rotations.
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return map[string]string{"client.radosgw.gateway": "reports client release octopus"}, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	res, err = RotateManagedClients(context.Background(), nil, "aes256k", nil, nil)
	require.NoError(t, err)
	assert.False(t, res.HasBlockers, "session compatibility must not gate rotation")
	assert.Equal(t, []string{"client.radosgw.gateway"}, res.RotatedClients)

	// 5. Resume progress: clients already rotated on a previous attempt are
	//    skipped and progress is extended as the remaining ones complete.
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return nil, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.rbd-mirror.node1", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	progress := &AuthRotationProgress{RotatedClients: []string{"client.radosgw.gateway"}}
	res, err = RotateManagedClients(context.Background(), nil, "aes256k", progress, nil)
	require.NoError(t, err)
	assert.False(t, res.HasBlockers)
	assert.Equal(t, []string{"client.rbd-mirror.node1"}, res.RotatedClients)
	assert.Equal(t, []string{"client.radosgw.gateway", "client.rbd-mirror.node1"}, progress.RotatedClients)
}

func TestDisallowInsecureLegacyCiphers(t *testing.T) {
	origGetCiphers := getMonCiphersFunc
	origSetAllowed := setMonAllowedCiphersFunc
	origHealth := getAuthHealthWarningsFunc
	origPollTimeout := authHealthPollTimeout
	origPollInterval := authHealthPollInterval
	defer func() {
		getMonCiphersFunc = origGetCiphers
		setMonAllowedCiphersFunc = origSetAllowed
		getAuthHealthWarningsFunc = origHealth
		authHealthPollTimeout = origPollTimeout
		authHealthPollInterval = origPollInterval
	}()
	authHealthPollTimeout = 200 * time.Millisecond
	authHealthPollInterval = time.Millisecond

	// 1. Non-aes256k: no-op
	err := DisallowInsecureLegacyCiphers(context.Background(), "aes")
	require.NoError(t, err)

	// 2. Lockout prevention failure: insecure service entities still present
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureServiceKeyType: true, InsecureServiceDetails: []string{"osd.0 on aes"}}, nil
	}
	err = DisallowInsecureLegacyCiphers(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "service entities still use insecure key types")

	// 3. Lockout prevention failure: insecure client entities still present
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureClientKeyType: true, InsecureClientDetails: []string{"client.cinder on aes"}}, nil
	}
	err = DisallowInsecureLegacyCiphers(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "client entities still use insecure key types")

	// 4. Lockout prevention failure: insecure service tickets
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureServiceTickets: true}, nil
	}
	err = DisallowInsecureLegacyCiphers(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "service tickets still using insecure cipher")

	// 5. Success case
	healthWarningAllowed := true
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureKeysAllowed: healthWarningAllowed}, nil
	}
	currentAllowed := []string{"aes", "aes256k"}
	setMonAllowedCiphersFunc = func(ctx context.Context, ciphers []string) error {
		currentAllowed = ciphers
		healthWarningAllowed = false
		return nil
	}
	getMonCiphersFunc = func(ctx context.Context) (MonCiphers, error) {
		return MonCiphers{AuthAllowedCiphers: currentAllowed}, nil
	}

	err = DisallowInsecureLegacyCiphers(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, []string{"aes256k"}, currentAllowed)

	// 6. Stale read right after restricting the ciphers: the warning clears
	//    on a later poll (AuthMonitor tick) rather than immediately.
	healthWarningAllowed = true
	currentAllowed = []string{"aes", "aes256k"}
	setMonAllowedCiphersFunc = func(ctx context.Context, ciphers []string) error {
		currentAllowed = ciphers
		return nil
	}
	healthCalls := 0
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		healthCalls++
		// The change itself does not flip the warning; the "tick" lands on
		// the third poll.
		return AuthHealthWarnings{InsecureKeysAllowed: healthCalls < 3}, nil
	}
	err = DisallowInsecureLegacyCiphers(context.Background(), "aes256k")
	require.NoError(t, err)
	assert.Equal(t, []string{"aes256k"}, currentAllowed)

	// 7. Warning never clears: the stage fails after the poll budget.
	healthWarningAllowed = true
	currentAllowed = []string{"aes", "aes256k"}
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{InsecureKeysAllowed: true}, nil
	}
	err = DisallowInsecureLegacyCiphers(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH_INSECURE_KEYS_ALLOWED warning remains active")
}

func TestBuildAuthStatus(t *testing.T) {
	origDumpKeys := dumpAuthKeysFunc
	origHealth := getAuthHealthWarningsFunc
	defer func() {
		dumpAuthKeysFunc = origDumpKeys
		getAuthHealthWarningsFunc = origHealth
	}()

	// 1. Mixed ciphers across daemons and clients, with active health warnings.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "mon.", EntityType: "mon", KeyType: "aes256k"},
			{EntityName: "mgr.node-a", EntityType: "mgr", KeyType: "aes"},
			{EntityName: "osd.0", EntityType: "osd", KeyType: "aes"},
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes256k"},
			{EntityName: "client.rgw", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.notype", EntityType: "client", KeyType: ""},
		}, nil
	}
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{
			InsecureRotatingKeyType: true,
			InsecureKeysAllowed:     true,
		}, nil
	}

	resp, err := BuildAuthStatus(context.Background(), nil)
	require.NoError(t, err)

	// Daemon keys are counted in their own distribution.
	assert.Equal(t, map[string][]string{
		"aes256k": {"mon."},
		"aes":     {"mgr.node-a", "osd.0"},
	}, resp.ServiceDistribution)

	// Client keys keep their own distribution; a missing key type buckets as unknown.
	assert.Equal(t, map[string][]string{
		"aes256k": {"client.admin"},
		"aes":     {"client.rgw"},
		"unknown": {"client.notype"},
	}, resp.ClientDistribution)

	// Mixed Status carries counts only; names live in the distributions.
	assert.Equal(t, "1 clients on aes, 1 clients on aes256k, 1 clients on unknown", resp.Status)

	assert.Equal(t, []string{
		"AUTH_INSECURE_ROTATING_SERVICE_KEY_TYPE",
		"AUTH_INSECURE_KEYS_ALLOWED",
	}, resp.HealthWarnings)

	// 2. Uniform clients: spec "All client <cipher>" summary.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "mon.", EntityType: "mon", KeyType: "aes256k"},
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes256k"},
			{EntityName: "client.rgw", EntityType: "client", KeyType: "aes256k"},
		}, nil
	}
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{}, nil
	}

	resp, err = BuildAuthStatus(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, "All client aes256k", resp.Status)
	assert.Empty(t, resp.HealthWarnings)

	// 3. Health query failure is best effort and must not fail the status call.
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{}, fmt.Errorf("ceph down")
	}
	resp, err = BuildAuthStatus(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, resp.HealthWarnings)
}

func TestExecuteAuthRotationFullPipeline(t *testing.T) {
	origResolve := resolveTargetKeyTypeFunc
	origReadiness := checkAuthRotationReadinessFunc
	origCipherCompat := checkCipherCompatibilityFunc
	origPrepare := prepareAuthRotationFunc
	origRotateDaemons := rotateDaemonsFunc
	origActivate := activateAndCheckFunc
	origSwitchAuth := switchServiceAuthenticationFunc
	origPrevent := preventNewInsecureKeysFunc
	origRotateAdmin := rotateAdminKeyFunc
	origRotateClients := rotateManagedClientsFunc
	origFinalize := finalizeAuthRotationFunc
	origDump := dumpAuthKeysFunc
	defer func() {
		resolveTargetKeyTypeFunc = origResolve
		checkAuthRotationReadinessFunc = origReadiness
		checkCipherCompatibilityFunc = origCipherCompat
		prepareAuthRotationFunc = origPrepare
		rotateDaemonsFunc = origRotateDaemons
		activateAndCheckFunc = origActivate
		switchServiceAuthenticationFunc = origSwitchAuth
		preventNewInsecureKeysFunc = origPrevent
		rotateAdminKeyFunc = origRotateAdmin
		rotateManagedClientsFunc = origRotateClients
		finalizeAuthRotationFunc = origFinalize
		dumpAuthKeysFunc = origDump
	}()

	stages := []string{}
	// The finish stage verifies client.admin's cipher before disallowing
	// insecure ciphers; the admin key is NOT rotated by the pipeline anymore.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes256k"},
		}, nil
	}
	resolveTargetKeyTypeFunc = func(ctx context.Context, requestedType string) (string, error) {
		return "aes256k", nil
	}
	// The --client prerequisite gate runs before record init (outside the
	// pipeline stages); it must not hit the real ceph CLI.
	cipherGateCalls := []string{}
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		cipherGateCalls = append(cipherGateCalls, targetKeyType)
		return nil
	}
	checkAuthRotationReadinessFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		stages = append(stages, "readiness")
		return nil
	}
	prepareAuthRotationFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "prepare_auth")
		return nil
	}
	rotateDaemonsFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, progress *AuthRotationProgress, checkpoint func()) error {
		stages = append(stages, "rotate_daemons")
		return nil
	}
	activateAndCheckFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "activate_and_check")
		return nil
	}
	switchServiceAuthenticationFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "switch_service_auth")
		return nil
	}
	preventNewInsecureKeysFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "prevent_insecure_keys")
		return nil
	}
	rotateAdminKeyFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		stages = append(stages, "protect_admin")
		return nil
	}
	finalizeAuthRotationFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, lockToken func() int64) error {
		stages = append(stages, "finish_safely")
		return nil
	}

	// 1. Success case without blockers
	rotateManagedClientsFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, progress *AuthRotationProgress, checkpoint func()) (ClientRotationResult, error) {
		stages = append(stages, "rotate_clients")
		return ClientRotationResult{HasBlockers: false, RotatedClients: []string{"client.rgw"}}, nil
	}

	rec, err := ExecuteAuthRotation(context.Background(), nil, "aes256k", "")
	require.NoError(t, err)
	assert.Equal(t, "completed", rec.State)
	assert.Equal(t, []string{
		"readiness", "prepare_auth", "rotate_daemons", "activate_and_check",
		"switch_service_auth", "prevent_insecure_keys", "rotate_clients",
		"finish_safely",
	}, stages)

	// 2. Blocked case (unmanaged client present)
	stages = nil
	rotateManagedClientsFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, progress *AuthRotationProgress, checkpoint func()) (ClientRotationResult, error) {
		stages = append(stages, "rotate_clients")
		return ClientRotationResult{
			HasBlockers:    true,
			BlockerMessage: "Unmanaged credentials must be rotated manually before rotation can proceed",
		}, nil
	}

	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "")
	require.NoError(t, err)
	assert.Equal(t, "blocked", rec.State)
	assert.Contains(t, rec.Blocker, "Unmanaged credentials must be rotated manually")
	// Should not have reached finish_safely
	assert.NotContains(t, stages, "finish_safely")

	// 3. Single-client mode
	origRotateSingle := rotateSingleClientKeyFunc
	defer func() {
		rotateSingleClientKeyFunc = origRotateSingle
	}()

	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client"},
			{EntityName: "client.radosgw.gateway", EntityType: "client"},
			{EntityName: "mon.", EntityType: "mon"},
			{EntityName: "osd.0", EntityType: "osd"},
			{EntityName: "client.cinder", EntityType: "client"},
		}, nil
	}
	singleClientRotated := false
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		singleClientRotated = true
		assert.Equal(t, "client.radosgw.gateway", clientName)
		return nil
	}

	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "radosgw.gateway")
	require.NoError(t, err)
	assert.True(t, singleClientRotated)
	assert.Equal(t, "completed", rec.State)
	// The --client path enforces the upgrade prerequisite itself: the gate
	// ran exactly once, for the single-client run, with the resolved type.
	assert.Equal(t, []string{"aes256k"}, cipherGateCalls)
}

func TestExecuteAuthRotationSingleClientValidation(t *testing.T) {
	origResolve := resolveTargetKeyTypeFunc
	origDump := dumpAuthKeysFunc
	origRotateAdmin := rotateAdminKeyFunc
	origRotateSingle := rotateSingleClientKeyFunc
	origCipherCompat := checkCipherCompatibilityFunc
	defer func() {
		resolveTargetKeyTypeFunc = origResolve
		dumpAuthKeysFunc = origDump
		rotateAdminKeyFunc = origRotateAdmin
		rotateSingleClientKeyFunc = origRotateSingle
		checkCipherCompatibilityFunc = origCipherCompat
	}()

	resolveTargetKeyTypeFunc = func(ctx context.Context, requestedType string) (string, error) {
		return "aes256k", nil
	}
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		return nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client"},
			{EntityName: "client.radosgw.gateway", EntityType: "client"},
			{EntityName: "client.siteb", EntityType: "client"},
			{EntityName: "client.fsmir-vol1-rem1", EntityType: "client"},
			{EntityName: "mon.", EntityType: "mon"},
			{EntityName: "mgr.node1", EntityType: "mgr"},
			{EntityName: "osd.0", EntityType: "osd"},
			{EntityName: "mds.node1", EntityType: "mds"},
		}, nil
	}

	adminRotated := false
	rotateAdminKeyFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		adminRotated = true
		return nil
	}
	singleClientRotated := false
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		singleClientRotated = true
		return nil
	}

	// 1. --client client.admin routes to the protected admin rotation, never
	//    through the generic pending-key path (which matches no admin keyring
	//    paths and would lock MicroCeph out on commit).
	rec, err := ExecuteAuthRotation(context.Background(), nil, "aes256k", "admin")
	require.NoError(t, err)
	assert.True(t, adminRotated)
	assert.False(t, singleClientRotated)
	assert.Equal(t, "completed", rec.State)
	// Single-client completions persist the finish_safely stage, matching the
	// full pipeline's terminal stage.
	assert.Equal(t, database.AuthRotationStageFinishSafely, rec.Stage)

	// 2. Unmanaged clients are refused up front: nothing is rotated and no
	//    rotation record would be persisted on the daemon path.
	adminRotated = false
	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "client.siteb")
	assert.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "not managed by MicroCeph")
	assert.False(t, adminRotated)
	assert.False(t, singleClientRotated)

	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "client.fsmir-vol1-rem1")
	assert.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "not managed by MicroCeph")

	// 3. Daemon entities are refused: they belong to the cluster-wide pipeline.
	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "osd.0")
	assert.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "daemon credential")

	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "mon.")
	assert.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "daemon credential")

	// 4. Unknown entities are refused.
	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "client.nosuch")
	assert.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "unknown client")

	// 5. Managed clients still pass validation and reach the generic path.
	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "client.radosgw.gateway")
	require.NoError(t, err)
	assert.True(t, singleClientRotated)
	assert.False(t, adminRotated)
	assert.Equal(t, "completed", rec.State)
}

func TestExecuteAuthRotationSingleClientCipherGate(t *testing.T) {
	origResolve := resolveTargetKeyTypeFunc
	origDump := dumpAuthKeysFunc
	origCipherCompat := checkCipherCompatibilityFunc
	origRotateSingle := rotateSingleClientKeyFunc
	defer func() {
		resolveTargetKeyTypeFunc = origResolve
		dumpAuthKeysFunc = origDump
		checkCipherCompatibilityFunc = origCipherCompat
		rotateSingleClientKeyFunc = origRotateSingle
	}()

	resolveTargetKeyTypeFunc = func(ctx context.Context, requestedType string) (string, error) {
		return requestedType, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	rotated := false
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		rotated = true
		return nil
	}

	// 1. Mid-upgrade cluster (a daemon binary predates aes256k support):
	//    refused synchronously, BEFORE any key operation or record init.
	checkedTypes := []string{}
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		checkedTypes = append(checkedTypes, targetKeyType)
		if targetKeyType == "aes256k" {
			return fmt.Errorf("osd daemons on release ceph version 19.2.5 (hash) squid (stable) do not support aes256k; upgrade every cluster member before rotating to aes256k")
		}
		return nil
	}
	rec, err := ExecuteAuthRotation(context.Background(), nil, "aes256k", "client.radosgw.gateway")
	require.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "cipher compatibility")
	assert.Contains(t, err.Error(), "19.2.5")
	assert.False(t, rotated, "no key may be minted when the upgrade prerequisite is unmet")

	// 2. aes rotations stay ungated: the gate runs but no-ops for aes.
	rec, err = ExecuteAuthRotation(context.Background(), nil, "aes", "client.radosgw.gateway")
	require.NoError(t, err)
	assert.True(t, rotated)
	assert.Equal(t, "completed", rec.State)
	assert.Equal(t, []string{"aes256k", "aes"}, checkedTypes)

	// 3. Resume with an empty --key-type: the gate must check the record's
	//    target, not the (deliberately unresolved) empty request.
	db := newAuthRotationSQLiteDB(t)
	err = (&sqliteTxAdapter{db: db}).Transaction(mcTypes.ContextWithLogger(context.Background()), func(ctx context.Context, tx *sql.Tx) error {
		return database.SetAuthRotation(ctx, tx, database.AuthRotationRecord{
			TargetKeyType: "aes256k",
			State:         database.AuthRotationStateBlocked,
			Stage:         database.AuthRotationStageRotateClients,
			ClientName:    "client.radosgw.gateway",
			Blocker:       "paused",
		})
	})
	require.NoError(t, err)

	checkedTypes = nil
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		checkedTypes = append(checkedTypes, targetKeyType)
		return nil
	}
	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: &sqliteTxAdapter{db: db}}}
	_, err = ExecuteAuthRotation(mcTypes.ContextWithLogger(context.Background()), state, "", "client.radosgw.gateway")
	require.NoError(t, err)
	assert.Equal(t, []string{"aes256k"}, checkedTypes,
		"the gate must check the resumed record's target, not the empty request")
	require.Eventually(t, func() bool {
		var stateStr string
		err := db.QueryRow(`SELECT state FROM auth_rotation WHERE id = 1`).Scan(&stateStr)
		return err == nil && stateStr == database.AuthRotationStateCompleted
	}, 5*time.Second, 10*time.Millisecond)
}

func TestExecuteAuthRotationFullRequiresKeyType(t *testing.T) {
	origResolve := resolveTargetKeyTypeFunc
	origReadiness := checkAuthRotationReadinessFunc
	defer func() {
		resolveTargetKeyTypeFunc = origResolve
		checkAuthRotationReadinessFunc = origReadiness
	}()

	// The trap the requirement guards against: the cluster's preferred
	// cipher is still aes, so a bare full rotation would re-key everything
	// to aes and report success without advancing the cipher migration.
	resolveTargetKeyTypeFunc = func(ctx context.Context, requestedType string) (string, error) {
		if requestedType == "" {
			return "aes", nil
		}
		return requestedType, nil
	}
	readinessRan := false
	checkAuthRotationReadinessFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		readinessRan = true
		return nil
	}

	rec, err := ExecuteAuthRotation(context.Background(), nil, "", "")
	require.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "--key-type is required for a full rotation")
	assert.False(t, readinessRan, "the refusal must happen before any rotation work starts")

	// An explicit --key-type proceeds past the gate into the pipeline.
	checkAuthRotationReadinessFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		return fmt.Errorf("stop here")
	}
	_, err = ExecuteAuthRotation(context.Background(), nil, "aes256k", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stop here")

	// --client rotations keep the preferred-cipher default and may omit it.
	checkCipherCalls := []string{}
	origCipherCompat := checkCipherCompatibilityFunc
	defer func() { checkCipherCompatibilityFunc = origCipherCompat }()
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		checkCipherCalls = append(checkCipherCalls, targetKeyType)
		return nil
	}
	origDump := dumpAuthKeysFunc
	defer func() { dumpAuthKeysFunc = origDump }()
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{{EntityName: "client.radosgw.gateway", EntityType: "client"}}, nil
	}
	origRotateSingle := rotateSingleClientKeyFunc
	defer func() { rotateSingleClientKeyFunc = origRotateSingle }()
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		assert.Equal(t, "aes", targetKeyType, "an omitted --key-type resolves to the preferred cipher for --client")
		return nil
	}

	rec, err = ExecuteAuthRotation(context.Background(), nil, "", "client.radosgw.gateway")
	require.NoError(t, err)
	assert.Equal(t, "completed", rec.State)
	assert.Equal(t, []string{"aes"}, checkCipherCalls)
}

// A validation failure after the lock was taken must release it — with the
// database logger retained on the release's detached context — so the
// operator can correct the command immediately instead of being refused as
// "in progress" until the lease expires (reviewer contract: the record
// stays idle AND unlocked, and the corrected command is accepted at once).
// The sqlite adapter enforces microcluster's logger contract, so a release
// on a bare background context fails here exactly as it did in production.
func TestExecuteAuthRotationValidationFailureReleasesLock(t *testing.T) {
	origPipeline := runAuthRotationPipelineFunc
	defer func() { runAuthRotationPipelineFunc = origPipeline }()

	// Hold the accepted rotation's detached worker inside the stub until the
	// test is done, then wait for it to finish: a worker that outlives the
	// test would run the restored real pipeline against another test's mocks.
	pipelineGate := make(chan struct{})
	runAuthRotationPipelineFunc = func(ctx context.Context, s interfaces.StateInterface, rec *database.AuthRotationRecord, targetKeyType string, lockToken func() int64) (*database.AuthRotationRecord, error) {
		<-pipelineGate
		return rec, nil
	}

	db := newAuthRotationSQLiteDB(t)
	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: &sqliteTxAdapter{db: db}}}
	ctx := mcTypes.ContextWithLogger(context.Background())

	// 1. The bare full rotation is refused by the missing-key-type
	//    validation, AFTER the lock was acquired.
	rec, err := ExecuteAuthRotation(ctx, state, "", "")
	require.Error(t, err)
	assert.Nil(t, rec)
	assert.Contains(t, err.Error(), "--key-type is required for a full rotation")
	assert.NotContains(t, err.Error(), "failed to release the rotation lock")

	// 2. The refusal left the record idle AND unlocked: a release that
	//    silently failed (no logger on its context) would leave the token
	//    held here.
	var lockToken int64
	var recState string
	err = db.QueryRow("SELECT state, apply_lock_token FROM auth_rotation WHERE id = 1").Scan(&recState, &lockToken)
	require.NoError(t, err)
	assert.Equal(t, database.AuthRotationStateIdle, recState)
	assert.Zero(t, lockToken, "a rejected command must not hold the rotation lock")

	// 3. The corrected command is accepted immediately — not refused as
	//    "another auth rotation operation is currently in progress".
	rec, err = ExecuteAuthRotation(ctx, state, "aes256k", "")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "aes256k", rec.TargetKeyType)
	assert.Equal(t, database.AuthRotationStateInProgress, rec.State)

	// Let the detached worker complete and wait for its final lock release,
	// so no goroutine escapes the test.
	close(pipelineGate)
	require.Eventually(t, func() bool {
		var tok int64
		err := db.QueryRow("SELECT apply_lock_token FROM auth_rotation WHERE id = 1").Scan(&tok)
		return err == nil && tok == 0
	}, 10*time.Second, 10*time.Millisecond, "the detached worker must finish and release its lock inside the test")
}

// Fakes for the member-RPC boundary: the production fan-out and pipeline
// run for real, only the per-member request/response stands in for another
// node's daemon operations and acknowledgment.
type rotateTestConnector struct {
	mcTypes.Connector
	members mcTypes.Clients
}

func (c rotateTestConnector) Cluster(bool) (mcTypes.Clients, error) {
	return c.members, nil
}

type rotateTestMember struct {
	mcTypes.Client
	t        *testing.T
	name     string
	restarts int
	before   func() error
}

func (m *rotateTestMember) Query(_ context.Context, method string, prefix mcTypes.EndpointPrefix, path *url.URL, in any, out any) error {
	m.t.Helper()
	req, ok := in.(*types.MemberAuthRotateRequest)
	require.True(m.t, ok, "expected a per-member daemon rotation request")
	if !slices.Contains(req.Skip, m.name) {
		if m.before != nil {
			if err := m.before(); err != nil {
				return err
			}
		}
		m.restarts++
	}
	resp, ok := out.(*types.MemberAuthRotateResponse)
	require.True(m.t, ok, "expected a per-member daemon rotation response")
	resp.Hostname = m.name
	return nil
}

// Resume qualification (the reviewer scenario): an acknowledged member must
// not be re-requested when the coordinator resumes — whether the first
// attempt ended with an ordinary member error or was interrupted mid-RPC
// with no error return at all. The latter used to lose every in-stage
// acknowledgment: progress was persisted only at stage end or on failure.
func TestResumeSkipsAcknowledgedMemberAfterInterruption(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt bool
	}{
		{name: "member_error"},
		{name: "coordinator_interruption", interrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SNAP_COMMON", t.TempDir()) // No daemons or keyrings on the coordinator.
			ctx := mcTypes.ContextWithLogger(context.Background())
			db := &sqliteTxAdapter{db: newAuthRotationSQLiteDB(t)}

			origGetKeyring := getEntityKeyringFunc
			origHealth := getAuthHealthWarningsFunc
			defer func() {
				getEntityKeyringFunc = origGetKeyring
				getAuthHealthWarningsFunc = origHealth
			}()
			getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
				return "[mon.]\n", nil
			}
			// Stop the resumed run at the next stage; the daemon fan-out is
			// the behavior under test, not client rotation or cipher policy.
			activationUnavailable := fmt.Errorf("fixture ends at daemon activation check")
			getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
				return AuthHealthWarnings{}, activationUnavailable
			}

			initialToken := time.Unix(1700000000, 0).UnixNano()
			first := &database.AuthRotationRecord{
				State:         database.AuthRotationStateInProgress,
				Stage:         database.AuthRotationStageRotateDaemons,
				TargetKeyType: "aes256k",
				StepProgress:  (&AuthRotationProgress{MonRotated: true}).String(),
			}
			err := db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
				claimed, err := database.TryAcquireAuthRotationLock(ctx, tx, initialToken, initialToken-int64(authRotationLockLease))
				if err != nil {
					return err
				}
				if !claimed {
					return fmt.Errorf("fixture could not acquire the rotation lease")
				}
				return database.SetAuthRotation(ctx, tx, *first)
			})
			require.NoError(t, err)

			b := &rotateTestMember{t: t, name: "node-b"}
			c := &rotateTestMember{t: t, name: "node-c"}
			connector := rotateTestConnector{members: mcTypes.Clients{b, c}}
			firstState := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: db, ConnectorObj: connector}}
			memberFailure := fmt.Errorf("fixture member RPC returned an error")
			interruption := fmt.Errorf("fixture interrupted the coordinator during node-c RPC")
			c.before = func() error {
				require.Equal(t, 1, b.restarts, "node-b must have completed before the node-c RPC begins")
				if tc.interrupt {
					// Unwind the real fan-out and pipeline without a returned
					// stage error (runs Go defers; not an OS crash).
					panic(interruption)
				}
				return memberFailure
			}
			firstAttempt := func() error {
				_, err := runAuthRotationPipeline(ctx, firstState, first, first.TargetKeyType, func() int64 { return initialToken })
				return err
			}
			if tc.interrupt {
				require.PanicsWithValue(t, interruption, func() { _ = firstAttempt() })
			} else {
				require.ErrorIs(t, firstAttempt(), memberFailure)
			}
			require.Equal(t, 1, b.restarts)
			require.Zero(t, c.restarts)

			// Resume from the singleton record with a fresh lock token,
			// advancing the lease cutoff instead of waiting.
			resumeToken := initialToken + int64(authRotationLockLease+time.Second)
			storedState := database.AuthRotationStateFailed
			if tc.interrupt {
				storedState = database.AuthRotationStateInProgress
			}
			var stored, resumed *database.AuthRotationRecord
			var resuming bool
			err = db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
				if !tc.interrupt {
					released, err := database.ReleaseAuthRotationLock(ctx, tx, initialToken)
					if err != nil {
						return err
					}
					if !released {
						return fmt.Errorf("fixture could not release the first attempt's lease")
					}
				}
				claimed, err := database.TryAcquireAuthRotationLock(ctx, tx, resumeToken, resumeToken-int64(authRotationLockLease))
				if err != nil {
					return err
				}
				if !claimed {
					return fmt.Errorf("fixture could not acquire the resume lease")
				}
				stored, err = database.GetAuthRotation(ctx, tx)
				if err != nil {
					return err
				}
				resumed, resuming, err = database.InitOrResumeAuthRotation(ctx, tx, "aes256k", "")
				return err
			})
			require.NoError(t, err)
			require.True(t, resuming)
			require.Equal(t, storedState, stored.State)
			require.Equal(t, database.AuthRotationStageRotateDaemons, stored.Stage)

			c.before = nil
			resumeState := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: db, ConnectorObj: connector}}
			_, err = runAuthRotationPipeline(ctx, resumeState, resumed, resumed.TargetKeyType, func() int64 { return resumeToken })
			require.ErrorIs(t, err, activationUnavailable)
			assert.Equal(t, 1, c.restarts, "resume must rotate the unfinished member")
			assert.Equal(t, 1, b.restarts, "resume must not re-request the acknowledged member")
		})
	}
}

// A suspended coordinator returning from a Ceph operation before its
// heartbeat notices that another worker took over must not modify the new
// owner's rotation record: every record write — stage transitions, progress,
// finalization — is verified against the lock (the reviewer scenarios). Only
// the Ceph operations are replaced; the pipeline and database writes are
// real, and the lease expiry is deterministic (A's token is backdated).
func TestRotationRecordWritesRequireLockOwnership(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage string
	}{
		{"stage_update_after_takeover", database.AuthRotationStageActivateAndCheck},
		{"finalization_after_abort_and_new_run", database.AuthRotationStageFinishSafely},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := mcTypes.ContextWithLogger(context.Background())
			db := &sqliteTxAdapter{db: newAuthRotationSQLiteDB(t)}
			state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: db}}
			readRecord := func() *database.AuthRotationRecord {
				t.Helper()
				var rec *database.AuthRotationRecord
				err := db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
					var err error
					rec, err = database.GetAuthRotation(ctx, tx)
					return err
				})
				require.NoError(t, err)
				return rec
			}
			acquire := func(token int64, client string, resume bool) {
				t.Helper()
				err := db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
					ok, err := database.TryAcquireAuthRotationLock(ctx, tx, token, token-int64(authRotationLockLease))
					require.NoError(t, err)
					require.True(t, ok)
					_, resumed, err := database.InitOrResumeAuthRotation(ctx, tx, "aes256k", client)
					require.NoError(t, err)
					require.Equal(t, resume, resumed)
					return nil
				})
				require.NoError(t, err)
			}

			// Backdate A's lease instead of sleeping through a real expiry.
			a := time.Now().Add(-authRotationLockLease - time.Second).UnixNano()
			acquire(a, "", false)
			err := db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
				return database.SetAuthRotationStage(ctx, tx, tc.stage, "{}")
			})
			require.NoError(t, err)
			old := readRecord()
			require.Equal(t, a, old.ApplyLockToken)

			var before *database.AuthRotationRecord
			takeover := func(context.Context, string) error {
				if tc.stage == database.AuthRotationStageFinishSafely {
					// An operator aborts the abandoned run and starts a
					// different one.
					_, aborted, err := AbortAuthRotation(ctx, state)
					require.NoError(t, err)
					require.True(t, aborted)
					acquire(time.Now().UnixNano(), "client.radosgw.gateway", false)
				} else {
					acquire(time.Now().UnixNano(), "", true)
				}
				before = readRecord()
				require.NotEqual(t, a, before.ApplyLockToken)
				require.Equal(t, database.AuthRotationStateInProgress, before.State)

				// Control: the lock-checked writer refuses A's stale token.
				err := db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
					written, err := database.PersistRotationRecordIfLocked(ctx, tx, a, *old)
					require.NoError(t, err)
					require.False(t, written)
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, before, readRecord())
				return nil
			}

			origActivate, origSwitch := activateAndCheckFunc, switchServiceAuthenticationFunc
			origDump, origDisallow := dumpAuthKeysFunc, disallowInsecureLegacyCiphersFunc
			t.Cleanup(func() {
				activateAndCheckFunc, switchServiceAuthenticationFunc = origActivate, origSwitch
				dumpAuthKeysFunc, disallowInsecureLegacyCiphersFunc = origDump, origDisallow
			})
			activateAndCheckFunc = takeover
			disallowInsecureLegacyCiphersFunc = takeover
			dumpAuthKeysFunc = func(context.Context) ([]AuthKeyEntry, error) {
				return []AuthKeyEntry{{EntityName: "client.admin", EntityType: "client", KeyType: "aes256k"}}, nil
			}
			switchServiceAuthenticationFunc = func(context.Context, string) error {
				return fmt.Errorf("stop after the first post-takeover stage transition")
			}

			// A may report a lost lease or a stage failure. What matters to B
			// and the polling CLI is that A cannot change B's persisted
			// record: neither the next stage transition (case 1) nor the
			// completion write (case 2) may land.
			_, err = runAuthRotationPipeline(ctx, state, old, old.TargetKeyType, func() int64 { return a })
			require.NotNil(t, before, "pipeline did not reach takeover: %v", err)
			after := readRecord()
			t.Logf("client=%q before=%s/%s after=%s/%s", before.ClientName, before.State, before.Stage, after.State, after.Stage)
			require.Equal(t, before, after, "a stale coordinator must not modify the new owner's rotation")
		})
	}
}

func TestRunAuthRotationPipelineResume(t *testing.T) {
	origReadiness := checkAuthRotationReadinessFunc
	origPrepare := prepareAuthRotationFunc
	origRotateDaemons := rotateDaemonsFunc
	origActivate := activateAndCheckFunc
	origSwitch := switchServiceAuthenticationFunc
	origPrevent := preventNewInsecureKeysFunc
	origAdmin := rotateAdminKeyFunc
	origClients := rotateManagedClientsFunc
	origFinalize := finalizeAuthRotationFunc
	origDump := dumpAuthKeysFunc
	defer func() {
		checkAuthRotationReadinessFunc = origReadiness
		prepareAuthRotationFunc = origPrepare
		rotateDaemonsFunc = origRotateDaemons
		activateAndCheckFunc = origActivate
		switchServiceAuthenticationFunc = origSwitch
		preventNewInsecureKeysFunc = origPrevent
		rotateAdminKeyFunc = origAdmin
		rotateManagedClientsFunc = origClients
		finalizeAuthRotationFunc = origFinalize
		dumpAuthKeysFunc = origDump
	}()

	stages := []string{}
	checkAuthRotationReadinessFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		stages = append(stages, "readiness")
		return nil
	}
	prepareAuthRotationFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "prepare_auth")
		return nil
	}
	rotateDaemonsFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, progress *AuthRotationProgress, checkpoint func()) error {
		stages = append(stages, "rotate_daemons")
		return nil
	}
	activateAndCheckFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "activate_and_check")
		return nil
	}
	switchServiceAuthenticationFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "switch_service_auth")
		return nil
	}
	preventNewInsecureKeysFunc = func(ctx context.Context, targetKeyType string) error {
		stages = append(stages, "prevent_insecure_keys")
		return nil
	}
	rotateAdminKeyFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		stages = append(stages, "protect_admin")
		return nil
	}
	finalizeAuthRotationFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, lockToken func() int64) error {
		stages = append(stages, "finish_safely")
		return nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.rbd-mirror.node1", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	rotateManagedClientsFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, progress *AuthRotationProgress, checkpoint func()) (ClientRotationResult, error) {
		stages = append(stages, "rotate_clients")
		assert.NotNil(t, progress)
		assert.True(t, progress.MonRotated)
		assert.Equal(t, []string{"node-b", "node-a"}, progress.RotatedMembers)
		return ClientRotationResult{HasBlockers: false}, nil
	}

	// A record blocked/failed mid-run at switch_service_auth carries completed
	// progress; the resume must skip every stage before it and the already
	// rotated client, and must close the record as completed.
	rec := &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageSwitchServiceAuth,
		StepProgress:  `{"mon_rotated":true,"rotated_members":["node-b","node-a"],"rotated_clients":["client.radosgw.gateway"]}`,
	}

	rec, err := runAuthRotationPipeline(context.Background(), nil, rec, "aes256k", nil)
	require.NoError(t, err)
	assert.Equal(t, "completed", rec.State)
	assert.Equal(t, []string{
		"switch_service_auth", "prevent_insecure_keys", "rotate_clients",
		"finish_safely",
	}, stages)
}

func TestRunAuthRotationPipelineFailedState(t *testing.T) {
	origPrepare := prepareAuthRotationFunc
	origReadiness := checkAuthRotationReadinessFunc
	origClients := rotateManagedClientsFunc
	origDump := dumpAuthKeysFunc
	origSingle := rotateSingleClientKeyFunc
	origInspect := inspectClientSessionAdvisoriesFunc
	defer func() {
		prepareAuthRotationFunc = origPrepare
		checkAuthRotationReadinessFunc = origReadiness
		rotateManagedClientsFunc = origClients
		dumpAuthKeysFunc = origDump
		rotateSingleClientKeyFunc = origSingle
		inspectClientSessionAdvisoriesFunc = origInspect
	}()

	// 1. Stage failure records the failed state with the error detail, and a
	//    dead run no longer looks like a live one.
	checkAuthRotationReadinessFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		return nil
	}
	prepareAuthRotationFunc = func(ctx context.Context, targetKeyType string) error {
		return fmt.Errorf("mon not ready")
	}

	rec := &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageReadiness,
	}
	rec, err := runAuthRotationPipeline(context.Background(), nil, rec, "aes256k", nil)
	require.Error(t, err)
	assert.Equal(t, database.AuthRotationStateFailed, rec.State)
	assert.Contains(t, rec.Detail, "auth preparation failed")
	assert.Contains(t, rec.Detail, "mon not ready")

	// 2. A mid-stage client failure persists the entities rotated so far in
	//    the record's step progress, so a resume skips them.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.rbd-mirror.node1", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	rotateManagedClientsFunc = RotateManagedClients
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return nil, nil
	}
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		if clientName == "client.rbd-mirror.node1" {
			return fmt.Errorf("keyring write failed")
		}
		return nil
	}

	rec = &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageRotateClients,
		StepProgress:  `{"mon_rotated":true,"rotated_members":["node-a"]}`,
	}
	rec, err = runAuthRotationPipeline(context.Background(), nil, rec, "aes256k", nil)
	require.Error(t, err)
	assert.Equal(t, database.AuthRotationStateFailed, rec.State)
	assert.Contains(t, rec.Detail, "client key rotation failed")
	assert.Contains(t, rec.StepProgress, "client.radosgw.gateway")
	assert.NotContains(t, rec.StepProgress, "client.rbd-mirror.node1")
}

func TestAuthRotationProgressEncoding(t *testing.T) {
	// Empty payload: empty progress, nothing skipped.
	p := parseAuthRotationProgress("")
	assert.False(t, p.MonRotated)
	assert.Empty(t, p.RotatedMembers)
	assert.Equal(t, "{}", p.String())

	// Round trip.
	p = parseAuthRotationProgress(`{"mon_rotated":true,"rotated_members":["node-a"],"rotated_clients":["client.rgw"]}`)
	assert.True(t, p.MonRotated)
	assert.Equal(t, []string{"node-a"}, p.RotatedMembers)
	assert.Equal(t, []string{"client.rgw"}, p.RotatedClients)

	// Garbage payload: empty progress instead of a panic, with a warning.
	garbage := parseAuthRotationProgress("not-json{")
	assert.False(t, garbage.MonRotated)
	assert.Empty(t, garbage.RotatedMembers)
	assert.Equal(t, "{}", garbage.String())
}

func TestRunAuthRotationPipelineAdminOptIn(t *testing.T) {
	origFinalize := finalizeAuthRotationFunc
	origDump := dumpAuthKeysFunc
	defer func() {
		finalizeAuthRotationFunc = origFinalize
		dumpAuthKeysFunc = origDump
	}()

	finalized := false
	finalizeAuthRotationFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string, lockToken func() int64) error {
		finalized = true
		return nil
	}

	// 1. client.admin still on the old cipher: the finish pauses as blocked
	//    with an actionable message instead of rotating the shared admin key
	//    automatically or locking out its holders by disallowing the cipher.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.rgw", EntityType: "client", KeyType: "aes256k"},
		}, nil
	}

	rec := &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageFinishSafely,
	}
	rec, err := runAuthRotationPipeline(context.Background(), nil, rec, "aes256k", nil)
	require.NoError(t, err)
	assert.Equal(t, database.AuthRotationStateBlocked, rec.State)
	assert.Contains(t, rec.Blocker, "client.admin still uses cipher")
	assert.Contains(t, rec.Blocker, "microceph auth rotate --client client.admin")
	assert.False(t, finalized, "insecure ciphers must not be disallowed while client.admin holds one")

	// 2. client.admin already rotated (explicit opt-in happened): the finish
	//    proceeds and disallows insecure ciphers.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes256k"},
			{EntityName: "client.rgw", EntityType: "client", KeyType: "aes256k"},
		}, nil
	}

	rec = &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageFinishSafely,
	}
	rec, err = runAuthRotationPipeline(context.Background(), nil, rec, "aes256k", nil)
	require.NoError(t, err)
	assert.Equal(t, "completed", rec.State)
	assert.True(t, finalized)
}

func TestRunSingleClientRotationAdminSubStep(t *testing.T) {
	origAdmin := rotateAdminKeyFunc
	origSingle := rotateSingleClientKeyFunc
	defer func() {
		rotateAdminKeyFunc = origAdmin
		rotateSingleClientKeyFunc = origSingle
	}()

	adminRotated := false
	rotateAdminKeyFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		adminRotated = true
		return nil
	}
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		t.Error("admin rotation must route to the protected admin rotation")
		return fmt.Errorf("must not be called")
	}

	// 1. Dedicated run (record filter matches the request): completes.
	rec := &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageReadiness,
		ClientName:    "client.admin",
	}
	rec, err := runSingleClientRotation(context.Background(), nil, rec, "client.admin", "aes256k", nil)
	require.NoError(t, err)
	assert.True(t, adminRotated)
	assert.Equal(t, database.AuthRotationStateCompleted, rec.State)

	// 2. Sub-step of an incomplete full run (record filter empty because the
	//    pipeline no longer rotates client.admin itself): the admin rotation
	//    completes and the paused pipeline resumes from its own stage, so the
	//    triggering command (which tracks the record until it leaves
	//    in_progress) can observe completion instead of waiting forever.
	rec = &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateBlocked,
		Stage:         database.AuthRotationStageFinishSafely,
		Blocker:       "client.admin still uses cipher",
	}
	pipelineResumed := false
	origPipeline := runAuthRotationPipelineFunc
	defer func() { runAuthRotationPipelineFunc = origPipeline }()
	runAuthRotationPipelineFunc = func(ctx context.Context, s interfaces.StateInterface, rec *database.AuthRotationRecord, resolvedKeyType string, lockToken func() int64) (*database.AuthRotationRecord, error) {
		pipelineResumed = true
		assert.Equal(t, database.AuthRotationStageFinishSafely, rec.Stage, "the resume must start from the paused stage")
		assert.Empty(t, rec.Blocker, "the admin blocker must be cleared before resuming")
		rec.State = database.AuthRotationStateCompleted
		return rec, nil
	}
	rec, err = runSingleClientRotation(context.Background(), nil, rec, "client.admin", "aes256k", nil)
	require.NoError(t, err)
	assert.True(t, adminRotated)
	assert.True(t, pipelineResumed, "the sub-step must resume the paused pipeline so its completion is observable")
	assert.Equal(t, database.AuthRotationStateCompleted, rec.State)
}

func TestUpdateAdminKeyringFiles(t *testing.T) {
	// Sandbox the snap paths.
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "current", "conf"), 0755))

	origSend := sendUpdateClientConfFunc
	defer func() { sendUpdateClientConfFunc = origSend }()

	secret := "AQB0ZXN0c2VjcmV0AQIDBAUGBwgJCgsMDQ4PAA=="

	// 1. Without a cluster: both local admin keyring files carry the secret.
	err := updateAdminKeyringFiles(context.Background(), nil, secret)
	require.NoError(t, err)
	for _, name := range []string{"ceph.keyring", "ceph.client.admin.keyring"} {
		parsed, err := ParseKeyring(filepath.Join(tmpDir, "current", "conf", name))
		require.NoError(t, err, name)
		assert.Equal(t, secret, parsed, name)
	}

	// 2. With a cluster: a distribution failure must fail the function. A
	//    member that misses the update would keep authenticating with the
	//    key the commit is about to revoke, so swallowing this used to
	//    complete the rotation with the cluster broken.
	si := mocks.NewStateInterface(t)
	si.On("ClusterState").Return(&mocks.MockState{ConnectorObj: mocks.NewConnectorInterface(t)}).Maybe()
	sendUpdateClientConfFunc = func(ctx context.Context, s interfaces.StateInterface) error {
		return fmt.Errorf("member unreachable")
	}
	err = updateAdminKeyringFiles(context.Background(), si, secret)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to distribute updated admin keyring")
}

func TestVersionSupportsAES256K(t *testing.T) {
	cases := map[string]bool{
		// Bare release numbers.
		"18.2.4":  false,
		"19.2.0":  false,
		"19.2.5":  false,
		"19.2.6":  true,
		"19.2.7":  true,
		"20.2.0":  false,
		"20.2.3":  false,
		"20.2.4":  true,
		"20.2.5":  true,
		"20.3.0":  true,
		"21.0.0":  true,
		"21.1.4":  true,
		"19.2":    false, // incomplete version string
		"garbage": false,
		"":        false,

		// The actual 'ceph versions -f json' key format: full ceph_version
		// metadata strings, not bare releases.
		"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)":    true,
		"ceph version 19.2.5 (aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa) squid (stable)":    false,
		"ceph version 20.2.3 (bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb) tentacle (stable)": false,
		"ceph version 20.2.4 (cccccccccccccccccccccccccccccccccccccccc) tentacle (stable)": true,
		"ceph version 18.2.4 (dddddddddddddddddddddddddddddddddddddddd) reef (stable)":     false,
		// Distro build suffixes ride on the patch number and must not break parsing.
		"ceph version 19.2.6-0ubuntu0.24.04 (eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee) squid (stable)": true,
		"ceph version squid (stable)": false,
	}

	for version, expected := range cases {
		assert.Equal(t, expected, versionSupportsAES256K(version), version)
	}
}

func TestCheckDaemonVersionsSupportAES256K(t *testing.T) {
	// Every daemon on a supporting release: passes. Keys use the actual
	// 'ceph versions -f json' format, full ceph_version metadata strings.
	err := checkDaemonVersionsSupportAES256K(`{
		"mon": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 1},
		"mgr": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 1},
		"osd": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 3, "ceph version 20.2.4 (cccccccccccccccccccccccccccccccccccccccc) tentacle (stable)": 1},
		"overall": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 5, "ceph version 20.2.4 (cccccccccccccccccccccccccccccccccccccccc) tentacle (stable)": 1}
	}`)
	require.NoError(t, err)

	// One daemon type on a release that predates the cipher: named in the error.
	err = checkDaemonVersionsSupportAES256K(`{
		"mon": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 1},
		"osd": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 2, "ceph version 19.2.5 (aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa) squid (stable)": 1}
	}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "osd")
	assert.Contains(t, err.Error(), "19.2.5")
	assert.Contains(t, err.Error(), "upgrade every cluster member")
}

func TestCheckCipherCompatibilityAES256K(t *testing.T) {
	r := mocks.NewRunner(t)
	common.ProcessExec = r
	origProcessExec := common.ProcessExec
	t.Cleanup(func() { common.ProcessExec = origProcessExec })

	featureOutput := `{
		"persistent": [{"features": "0x...", "names": ["cephx_auth_aes256k"]}]
	}`
	versionsSupported := `{"mon": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 1}, "osd": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 3}}`
	versionsMixed := `{"mon": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 1}, "osd": {"ceph version 19.2.6 (7c92624ce5e2f7e1e5e1a1b2c3d4e5f6a7b8c9d0) squid (stable)": 2, "ceph version 19.2.5 (aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa) squid (stable)": 1}}`

	r.On("RunCommandContext", mock.Anything, "ceph", "mon", "feature", "ls", "-f", "json").
		Return(featureOutput, nil).Maybe()
	r.On("RunCommandContext", mock.Anything, "ceph", "versions", "-f", "json").
		Return(versionsSupported, nil).Once()

	// Feature present and every daemon on a supporting release: passes.
	err := checkCipherCompatibility(context.Background(), "aes256k")
	require.NoError(t, err)

	// Daemon on a pre-cipher release: refused before any key changes.
	r2 := mocks.NewRunner(t)
	common.ProcessExec = r2
	r2.On("RunCommandContext", mock.Anything, "ceph", "mon", "feature", "ls", "-f", "json").
		Return(featureOutput, nil).Maybe()
	r2.On("RunCommandContext", mock.Anything, "ceph", "versions", "-f", "json").
		Return(versionsMixed, nil).Once()
	err = checkCipherCompatibility(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "osd daemons on release ceph version 19.2.5")

	// Monitors without the cephx_auth_aes256k feature (e.g. 19.2.0-19.2.5 or
	// 20.2.0-20.2.3 share their major with supporting point releases):
	// refused regardless of min_mon_release.
	r3 := mocks.NewRunner(t)
	common.ProcessExec = r3
	r3.On("RunCommandContext", mock.Anything, "ceph", "mon", "feature", "ls", "-f", "json").
		Return(`{"persistent": [{"features": "0x...", "names": ["luminous"]}]}`, nil).Once()
	err = checkCipherCompatibility(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cephx_auth_aes256k")

	// Feature query failure: refused (safe direction).
	r4 := mocks.NewRunner(t)
	common.ProcessExec = r4
	r4.On("RunCommandContext", mock.Anything, "ceph", "mon", "feature", "ls", "-f", "json").
		Return("", fmt.Errorf("mon unreachable")).Once()
	err = checkCipherCompatibility(context.Background(), "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch monitor features")

	// aes stays unconditional.
	r5 := mocks.NewRunner(t)
	common.ProcessExec = r5
	err = checkCipherCompatibility(context.Background(), "aes")
	require.NoError(t, err)
}

func TestResolveRotationTargetKeyType(t *testing.T) {
	origResolve := resolveTargetKeyTypeFunc
	defer func() { resolveTargetKeyTypeFunc = origResolve }()

	resolveCalls := []string{}
	resolveTargetKeyTypeFunc = func(ctx context.Context, requestedType string) (string, error) {
		resolveCalls = append(resolveCalls, requestedType)
		if requestedType == "" {
			return "aes", nil
		}
		return requestedType, nil
	}

	// Fresh rotation with an explicit type: resolved (validated) normally.
	resolved, err := resolveRotationTargetKeyType(context.Background(), false, "", "aes256k")
	require.NoError(t, err)
	assert.Equal(t, "aes256k", resolved)

	// Fresh rotation with an empty request: resolved from the preferred cipher.
	resolved, err = resolveRotationTargetKeyType(context.Background(), false, "", "")
	require.NoError(t, err)
	assert.Equal(t, "aes", resolved)

	// Resume with an empty request: the value passes through unresolved so
	// InitOrResumeAuthRotation inherits the record's target. Resolving here
	// would read the still-unchanged preferred cipher and reject resuming a
	// rotation that stopped before prepare_auth (the user-facing regression).
	resolved, err = resolveRotationTargetKeyType(context.Background(), true, "aes256k", "")
	require.NoError(t, err)
	assert.Equal(t, "", resolved)

	// Resume with an explicit type: passed through for the record check.
	resolved, err = resolveRotationTargetKeyType(context.Background(), true, "aes256k", "aes256k")
	require.NoError(t, err)
	assert.Equal(t, "aes256k", resolved)

	// Legacy record without a target: resolves as before.
	resolved, err = resolveRotationTargetKeyType(context.Background(), true, "", "")
	require.NoError(t, err)
	assert.Equal(t, "aes", resolved)

	// Resolution must only have run for the non-inherit cases.
	assert.Equal(t, []string{"aes256k", "", ""}, resolveCalls)
}

func TestRotateSingleClientKeyDistributesToConsumers(t *testing.T) {
	origPending := getOrCreatePendingKeyFunc
	origDump := dumpAuthKeysFunc
	origConsumers := clientConsumerMembersFunc
	origDistribute := distributeClientKeyringsFunc
	origCommit := commitPendingKeyFunc
	origGetKeyring := getEntityKeyringFunc
	defer func() {
		getOrCreatePendingKeyFunc = origPending
		dumpAuthKeysFunc = origDump
		clientConsumerMembersFunc = origConsumers
		distributeClientKeyringsFunc = origDistribute
		commitPendingKeyFunc = origCommit
		getEntityKeyringFunc = origGetKeyring
	}()

	newKey := "AQB0ZXN0bmV3a2V5AQIDBAUGBwgJCgsMDQ4PAA=="
	committedKeyring := "[client.radosgw.gateway]\n\tkey = " + newKey + "\n"

	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		assert.Equal(t, "client.radosgw.gateway", entity)
		return newKey, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes", PendingKeyType: "aes256k"},
		}, nil
	}
	// Shared credential: consumed by the coordinator (node-a) and node-b.
	clientConsumerMembersFunc = func(ctx context.Context, s interfaces.StateInterface, entity string) ([]string, error) {
		assert.Equal(t, "client.radosgw.gateway", entity)
		return []string{"node-a", "node-b"}, nil
	}

	log := []string{}
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		log = append(log, "commit")
		assert.Equal(t, "client.radosgw.gateway", entity)
		return nil
	}
	getEntityKeyringFunc = func(ctx context.Context, entity string) (string, error) {
		log = append(log, "fetch-committed")
		return committedKeyring, nil
	}
	distributeClientKeyringsFunc = func(ctx context.Context, s interfaces.StateInterface, localMember string, entity string, pendingSecret string, finalKeyring string, activate bool) (map[string]bool, error) {
		switch {
		case pendingSecret != "":
			// Staging round: must happen before the commit, and must NOT
			// activate — a consumer that loaded the pending key now would
			// promote it (first-use promotion) while other consumers still
			// hold the old key.
			assert.NotContains(t, log, "commit", "pending keyring must be staged before the commit retires the old key")
			assert.NotContains(t, log, "activate", "staging must complete on every consumer before any activation")
			assert.Equal(t, newKey, pendingSecret)
			assert.False(t, activate, "staging must not activate: first-use promotion would retire the old key before all consumers hold the new one")
			log = append(log, "stage")
		case activate:
			// Activation round: no keyring content, services reload only
			// after the commit retired the old key.
			assert.Empty(t, finalKeyring)
			assert.Contains(t, log, "commit", "consumers must not be activated before the commit")
			log = append(log, "activate")
		default:
			assert.Equal(t, committedKeyring, finalKeyring)
			assert.Contains(t, log, "activate", "finalization must follow activation")
			log = append(log, "finalize")
		}
		return map[string]bool{"node-a": true, "node-b": true}, nil
	}

	err := RotateSingleClientKey(context.Background(), nil, "client.radosgw.gateway", "aes256k")
	require.NoError(t, err)
	assert.Equal(t, []string{"stage", "commit", "activate", "fetch-committed", "finalize"}, log)
}

func TestRotateSingleClientKeyConsumerNotConfirmed(t *testing.T) {
	origPending := getOrCreatePendingKeyFunc
	origDump := dumpAuthKeysFunc
	origConsumers := clientConsumerMembersFunc
	origDistribute := distributeClientKeyringsFunc
	origCommit := commitPendingKeyFunc
	defer func() {
		getOrCreatePendingKeyFunc = origPending
		dumpAuthKeysFunc = origDump
		clientConsumerMembersFunc = origConsumers
		distributeClientKeyringsFunc = origDistribute
		commitPendingKeyFunc = origCommit
	}()

	newKey := "AQB0ZXN0bmV3a2V5AQIDBAUGBwgJCgsMDQ4PAA=="
	getOrCreatePendingKeyFunc = func(ctx context.Context, entity string) (string, error) {
		return newKey, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.radosgw.gateway", EntityType: "client", KeyType: "aes", PendingKeyType: "aes256k"},
		}, nil
	}
	clientConsumerMembersFunc = func(ctx context.Context, s interfaces.StateInterface, entity string) ([]string, error) {
		return []string{"node-a", "node-b", "node-c"}, nil
	}
	// node-c never confirms deployment (e.g. unreachable or stale service
	// record): the rotation must refuse to commit, leaving the old key active.
	distributeClientKeyringsFunc = func(ctx context.Context, s interfaces.StateInterface, localMember string, entity string, pendingSecret string, finalKeyring string, activate bool) (map[string]bool, error) {
		return map[string]bool{"node-a": true, "node-b": true}, nil
	}
	commitCalled := false
	commitPendingKeyFunc = func(ctx context.Context, entity string) error {
		commitCalled = true
		return nil
	}

	err := RotateSingleClientKey(context.Background(), nil, "client.radosgw.gateway", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node-c did not confirm deployment")
	assert.Contains(t, err.Error(), "not committing")
	assert.False(t, commitCalled, "commit must not run when a consumer has not received the key")
}

func TestPendingKeyAlreadyPromoted(t *testing.T) {
	origDump := dumpAuthKeysFunc
	defer func() { dumpAuthKeysFunc = origDump }()

	// Pending key still present: not promoted, the caller must commit.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{{EntityName: "client.x", EntityType: "client", KeyType: "aes", PendingKeyType: "aes256k"}}, nil
	}
	promoted, err := pendingKeyAlreadyPromoted(context.Background(), "client.x", "aes256k")
	require.NoError(t, err)
	assert.False(t, promoted)

	// No pending key and the active key already carries the target cipher:
	// first-use authentication promoted it.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{{EntityName: "client.x", EntityType: "client", KeyType: "aes256k", PendingKeyType: "none"}}, nil
	}
	promoted, err = pendingKeyAlreadyPromoted(context.Background(), "client.x", "aes256k")
	require.NoError(t, err)
	assert.True(t, promoted)

	// No pending key but the active key is still on the old cipher: not
	// promoted (the explicit commit surfaces Ceph's error for this state).
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{{EntityName: "client.x", EntityType: "client", KeyType: "aes", PendingKeyType: ""}}, nil
	}
	promoted, err = pendingKeyAlreadyPromoted(context.Background(), "client.x", "aes256k")
	require.NoError(t, err)
	assert.False(t, promoted)

	// Entity missing from the dump: an error, not a guess.
	_, err = pendingKeyAlreadyPromoted(context.Background(), "client.missing", "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRotateSingleClientKeySkipsCommitWhenAlreadyPromoted(t *testing.T) {
	origPending := getOrCreatePendingKeyFunc
	origDump := dumpAuthKeysFunc
	origConsumers := clientConsumerMembersFunc
	origDistribute := distributeClientKeyringsFunc
	origCommit := commitPendingKeyFunc
	origGetKeyring := getEntityKeyringFunc
	defer func() {
		getOrCreatePendingKeyFunc = origPending
		dumpAuthKeysFunc = origDump
		clientConsumerMembersFunc = origConsumers
		distributeClientKeyringsFunc = origDistribute
		commitPendingKeyFunc = origCommit
		getEntityKeyringFunc = origGetKeyring
	}()

	entity := "client.radosgw.gateway"
	newKey := "AQB0ZXN0bmV3a2V5AQIDBAUGBwgJCgsMDQ4PAA=="

	getOrCreatePendingKeyFunc = func(ctx context.Context, e string) (string, error) {
		return newKey, nil
	}
	dumpCalls := 0
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		dumpCalls++
		if dumpCalls == 1 {
			// ensurePendingKeyType: the pending key was minted with the
			// right cipher.
			return []AuthKeyEntry{{EntityName: entity, EntityType: "client", KeyType: "aes", PendingKeyType: "aes256k"}}, nil
		}
		// Promotion check: a staged consumer already authenticated with the
		// pending key and Ceph promoted it (first-use promotion).
		return []AuthKeyEntry{{EntityName: entity, EntityType: "client", KeyType: "aes256k", PendingKeyType: "none"}}, nil
	}
	clientConsumerMembersFunc = func(ctx context.Context, s interfaces.StateInterface, e string) ([]string, error) {
		return []string{"node-a"}, nil
	}
	commitCalled := false
	commitPendingKeyFunc = func(ctx context.Context, e string) error {
		commitCalled = true
		return nil
	}
	getEntityKeyringFunc = func(ctx context.Context, e string) (string, error) {
		return "[" + entity + "]\n\tkey = " + newKey + "\n", nil
	}
	rounds := []string{}
	distributeClientKeyringsFunc = func(ctx context.Context, s interfaces.StateInterface, localMember string, e string, pendingSecret string, finalKeyring string, activate bool) (map[string]bool, error) {
		switch {
		case pendingSecret != "":
			assert.False(t, activate)
			rounds = append(rounds, "stage")
		case activate:
			rounds = append(rounds, "activate")
		default:
			rounds = append(rounds, "finalize")
		}
		return map[string]bool{"node-a": true}, nil
	}

	err := RotateSingleClientKey(context.Background(), nil, entity, "aes256k")
	require.NoError(t, err)
	assert.False(t, commitCalled, "explicit commit must be skipped when first-use promotion already promoted the key")
	assert.Equal(t, []string{"stage", "activate", "finalize"}, rounds)
}

// Regression for the reported first-use promotion failure: the activation of
// a later consumer fails AFTER an earlier consumer was reloaded. The later
// consumer must not be left holding a revoked credential: staging completed
// for every consumer (in its own round, before any activation), so its
// keyring on disk already carries the new key.
func TestRotateSingleClientKeyStagesBeforeActivating(t *testing.T) {
	origPending := getOrCreatePendingKeyFunc
	origDump := dumpAuthKeysFunc
	origConsumers := clientConsumerMembersFunc
	origSend := sendClientDeployFunc
	origLocal := deployClientKeyringsLocallyFunc
	origCommit := commitPendingKeyFunc
	origGetKeyring := getEntityKeyringFunc
	defer func() {
		getOrCreatePendingKeyFunc = origPending
		dumpAuthKeysFunc = origDump
		clientConsumerMembersFunc = origConsumers
		sendClientDeployFunc = origSend
		deployClientKeyringsLocallyFunc = origLocal
		commitPendingKeyFunc = origCommit
		getEntityKeyringFunc = origGetKeyring
	}()

	entity := "client.radosgw.gateway"
	newKey := "AQB0ZXN0bmV3a2V5AQIDBAUGBwgJCgsMDQ4PAA=="

	getOrCreatePendingKeyFunc = func(ctx context.Context, e string) (string, error) {
		return newKey, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{{EntityName: entity, EntityType: "client", KeyType: "aes", PendingKeyType: "aes256k"}}, nil
	}
	clientConsumerMembersFunc = func(ctx context.Context, s interfaces.StateInterface, e string) ([]string, error) {
		return []string{"node-b", "node-c"}, nil
	}
	// The coordinator itself does not consume the credential.
	deployClientKeyringsLocallyFunc = func(ctx context.Context, s interfaces.StateInterface, localMember string, e string, pendingSecret string, finalKeyring string, activate bool) (bool, error) {
		return false, nil
	}

	requests := []types.MemberClientRotateRequest{}
	events := []string{}
	sendClientDeployFunc = func(ctx context.Context, s mcTypes.State, req types.MemberClientRotateRequest) (map[string][]string, error) {
		requests = append(requests, req)
		switch {
		case len(req.PendingKeys) > 0:
			// Staging round: both consumers confirm.
			events = append(events, "stage")
			return map[string][]string{"node-b": {entity}, "node-c": {entity}}, nil
		case len(req.Activate) > 0:
			// Activation round: node-b reloads (and with first-use promotion
			// semantics this is where the key flips); the fanout then fails
			// on node-c, the later consumer.
			events = append(events, "activate")
			return map[string][]string{"node-b": {entity}}, fmt.Errorf("node-c: connection refused")
		}
		return nil, fmt.Errorf("unexpected request: %+v", req)
	}
	commitPendingKeyFunc = func(ctx context.Context, e string) error {
		events = append(events, "commit")
		return nil
	}
	getEntityKeyringFunc = func(ctx context.Context, e string) (string, error) {
		events = append(events, "fetch-committed")
		return "[" + entity + "]\n\tkey = " + newKey + "\n", nil
	}

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a"}}
	err := RotateSingleClientKey(context.Background(), state, entity, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to activate rotated credential")

	// Ordering: the staging round completed for every consumer before the
	// commit and before any activation; the finalize round is never reached
	// after the activation failure.
	assert.Equal(t, []string{"stage", "commit", "activate"}, events)

	// The staging round carried the pending keyring with no activation ...
	require.Len(t, requests, 2)
	assert.Equal(t, map[string]string{entity: newKey}, requests[0].PendingKeys)
	assert.Empty(t, requests[0].Activate)
	// ... and the activation round only asked for the reload: node-c holds
	// the staged pending keyring despite failing to reload, so it loads the
	// new credential on its next successful service start instead of being
	// left with a revoked key.
	assert.Equal(t, []string{entity}, requests[1].Activate)
	assert.Empty(t, requests[1].PendingKeys)
}

// A staging failure on a later consumer must leave the cluster fully on the
// old credential: no commit, and no consumer activated.
func TestRotateSingleClientKeyStagingFailureSkipsCommitAndActivation(t *testing.T) {
	origPending := getOrCreatePendingKeyFunc
	origDump := dumpAuthKeysFunc
	origConsumers := clientConsumerMembersFunc
	origSend := sendClientDeployFunc
	origLocal := deployClientKeyringsLocallyFunc
	origCommit := commitPendingKeyFunc
	defer func() {
		getOrCreatePendingKeyFunc = origPending
		dumpAuthKeysFunc = origDump
		clientConsumerMembersFunc = origConsumers
		sendClientDeployFunc = origSend
		deployClientKeyringsLocallyFunc = origLocal
		commitPendingKeyFunc = origCommit
	}()

	entity := "client.radosgw.gateway"
	newKey := "AQB0ZXN0bmV3a2V5AQIDBAUGBwgJCgsMDQ4PAA=="

	getOrCreatePendingKeyFunc = func(ctx context.Context, e string) (string, error) {
		return newKey, nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{{EntityName: entity, EntityType: "client", KeyType: "aes", PendingKeyType: "aes256k"}}, nil
	}
	clientConsumerMembersFunc = func(ctx context.Context, s interfaces.StateInterface, e string) ([]string, error) {
		return []string{"node-b", "node-c"}, nil
	}
	deployClientKeyringsLocallyFunc = func(ctx context.Context, s interfaces.StateInterface, localMember string, e string, pendingSecret string, finalKeyring string, activate bool) (bool, error) {
		return false, nil
	}

	fanouts := 0
	sendClientDeployFunc = func(ctx context.Context, s mcTypes.State, req types.MemberClientRotateRequest) (map[string][]string, error) {
		fanouts++
		assert.Empty(t, req.Activate, "no activation may be requested while staging is incomplete")
		assert.NotEmpty(t, req.PendingKeys)
		// node-b staged, but the fanout fails on the later consumer node-c.
		return map[string][]string{"node-b": {entity}}, fmt.Errorf("node-c: connection refused")
	}
	commitCalled := false
	commitPendingKeyFunc = func(ctx context.Context, e string) error {
		commitCalled = true
		return nil
	}

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a"}}
	err := RotateSingleClientKey(context.Background(), state, entity, "aes256k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to stage pending keyring")
	assert.Equal(t, 1, fanouts, "the staging failure must abort before the activation and finalization rounds")
	assert.False(t, commitCalled, "commit must not run when staging failed: the old key is still the only one in use")
}

func TestClientConsumerMembers(t *testing.T) {
	origGetServices := getServicesFunc
	defer func() { getServicesFunc = origGetServices }()

	// RGW: shared credential, consumers from the services table.
	getServicesFunc = func(ctx context.Context, tx *sql.Tx, filters ...database.ServiceFilter) ([]database.Service, error) {
		return []database.Service{
			{Member: "node-a", Service: "rgw"},
			{Member: "node-b", Service: "rgw"},
		}, nil
	}
	state := &mocks.StateInterface{}
	mockDB := &mocks.MockDB{TxFn: func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
		return f(ctx, &sql.Tx{})
	}}
	state.On("ClusterState").Return(&mocks.MockState{ClusterName: "node-a", DBObj: mockDB}).Maybe()

	consumers, err := clientConsumerMembers(context.Background(), state, "client.radosgw.gateway")
	require.NoError(t, err)
	assert.Equal(t, []string{"node-a", "node-b"}, consumers)

	// Member-specific credentials: the consumer is named in the entity.
	consumers, err = clientConsumerMembers(context.Background(), nil, "client.nfs.abc-123.node-b")
	require.NoError(t, err)
	assert.Equal(t, []string{"node-b"}, consumers)

	consumers, err = clientConsumerMembers(context.Background(), nil, "client.rbd-mirror.node-b")
	require.NoError(t, err)
	assert.Equal(t, []string{"node-b"}, consumers)

	consumers, err = clientConsumerMembers(context.Background(), nil, "client.cephfs-mirror.node-c")
	require.NoError(t, err)
	assert.Equal(t, []string{"node-c"}, consumers)

	// Bootstrap keys have no persistent consumers.
	consumers, err = clientConsumerMembers(context.Background(), nil, "client.bootstrap-osd")
	require.NoError(t, err)
	assert.Empty(t, consumers)
}

func TestMemberConsumesEntity(t *testing.T) {
	origGetServices := getServicesFunc
	defer func() { getServicesFunc = origGetServices }()

	// Hostname-suffixed entities only match the member they name.
	assert.True(t, memberConsumesEntity(context.Background(), nil, "node-b", "client.nfs.abc-123.node-b"))
	assert.False(t, memberConsumesEntity(context.Background(), nil, "node-a", "client.nfs.abc-123.node-b"))
	assert.True(t, memberConsumesEntity(context.Background(), nil, "node-b", "client.rbd-mirror.node-b"))
	assert.False(t, memberConsumesEntity(context.Background(), nil, "node-a", "client.rbd-mirror.node-b"))
	assert.True(t, memberConsumesEntity(context.Background(), nil, "node-c", "client.cephfs-mirror.node-c"))
	assert.False(t, memberConsumesEntity(context.Background(), nil, "node-a", "client.cephfs-mirror.node-c"))

	// The shared rgw gateway requires the rgw service record.
	state := &mocks.StateInterface{}
	mockDB := &mocks.MockDB{TxFn: func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
		return f(ctx, &sql.Tx{})
	}}
	state.On("ClusterState").Return(&mocks.MockState{ClusterName: "node-a", DBObj: mockDB}).Maybe()

	getServicesFunc = func(ctx context.Context, tx *sql.Tx, filters ...database.ServiceFilter) ([]database.Service, error) {
		for _, f := range filters {
			if f.Member != nil && *f.Member == "node-a" && f.Service != nil && *f.Service == "rgw" {
				return []database.Service{{Member: "node-a", Service: "rgw"}}, nil
			}
		}
		return nil, nil
	}
	assert.True(t, memberConsumesEntity(context.Background(), state, "node-a", "client.radosgw.gateway"))
	assert.False(t, memberConsumesEntity(context.Background(), state, "node-b", "client.radosgw.gateway"))

	// Without cluster state the service check answers yes (unit-test path).
	assert.True(t, memberConsumesEntity(context.Background(), nil, "node-x", "client.radosgw.gateway"))
}

func TestRotateManagedClientsNFSExportClassification(t *testing.T) {
	origDumpKeys := dumpAuthKeysFunc
	origInspect := inspectClientSessionAdvisoriesFunc
	origRotateSingle := rotateSingleClientKeyFunc
	defer func() {
		dumpAuthKeysFunc = origDumpKeys
		inspectClientSessionAdvisoriesFunc = origInspect
		rotateSingleClientKeyFunc = origRotateSingle
	}()

	rotated := []string{}
	rotateSingleClientKeyFunc = func(ctx context.Context, s interfaces.StateInterface, clientName string, targetKeyType string) error {
		rotated = append(rotated, clientName)
		return nil
	}
	inspectClientSessionAdvisoriesFunc = func(ctx context.Context, targetKeyType string) (map[string]string, error) {
		return nil, nil
	}

	// The real database representation: an NFS placement recorded through
	// NFSServicePlacement.DbUpdate lands in grouped_services (service 'nfs',
	// group ID = cluster ID), NOT the plain services table.
	ctx := mcTypes.ContextWithLogger(context.Background())
	db := &sqliteTxAdapter{db: newNFSSchemaSQLiteDB(t, "node-a", "node-b")}
	placementState := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", Cert: &shared.CertInfo{}, DBObj: db}}
	nfs := &NFSServicePlacement{ClusterID: "review-cluster", V4MinVersion: 2, BindAddress: "10.0.0.10", BindPort: 2049}
	err := nfs.DbUpdate(ctx, placementState)
	require.NoError(t, err)

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: db}}

	// 'ceph nfs export create cephfs' creates export credentials named
	// client.nfs.<cluster-id>.<fs-name>.<hash>: the trailing component is the
	// export hash, not the NFS server's member name. They must be reported as
	// unmanaged (manual rotation), never rotated through a member named after
	// the hash.
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.nfs.review-cluster.node-a", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.nfs.review-cluster.export-vol.deadbeef", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.nfs.review-cluster.export-vol.cafebabe", EntityType: "client", KeyType: "aes256k"},
		}, nil
	}

	res, err := RotateManagedClients(ctx, state, "aes256k", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"client.nfs.review-cluster.node-a"}, rotated,
		"the server placement credential is managed and rotates")
	assert.True(t, res.HasBlockers)
	assert.Equal(t, []string{"client.nfs.review-cluster.export-vol.deadbeef"}, res.UnmanagedClients,
		"the legacy export credential blocks by name; the one already on the target cipher is skipped silently")
	assert.Contains(t, res.BlockerMessage, "Unmanaged credentials must be rotated manually")
	assert.Contains(t, res.BlockerMessage, "client.nfs.review-cluster.export-vol.deadbeef")
	assert.NotContains(t, res.BlockerMessage, "cafebabe")

	// Without cluster state the name-only classification is preserved: every
	// client.nfs.* entity stays managed (unit-test contract).
	rotated = nil
	res, err = RotateManagedClients(context.Background(), nil, "aes256k", nil, nil)
	require.NoError(t, err)
	assert.False(t, res.HasBlockers)
	assert.Len(t, rotated, 3)
}

func TestValidateSingleClientTargetNFSExportCredential(t *testing.T) {
	origDumpKeys := dumpAuthKeysFunc
	defer func() {
		dumpAuthKeysFunc = origDumpKeys
	}()

	// Placements through the real schema and DbUpdate: one with a plain
	// cluster ID, one with a dotted ID (allowed by NFSClusterIDRegex).
	ctx := mcTypes.ContextWithLogger(context.Background())
	db := &sqliteTxAdapter{db: newNFSSchemaSQLiteDB(t, "node-a", "node-b")}
	placementState := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", Cert: &shared.CertInfo{}, DBObj: db}}
	nfs := &NFSServicePlacement{ClusterID: "review-cluster", V4MinVersion: 2, BindAddress: "10.0.0.10", BindPort: 2049}
	err := nfs.DbUpdate(ctx, placementState)
	require.NoError(t, err)
	nfsDotted := &NFSServicePlacement{ClusterID: "dotted.cluster", V4MinVersion: 2, BindAddress: "10.0.0.10", BindPort: 2049}
	err = nfsDotted.DbUpdate(ctx, placementState)
	require.NoError(t, err)

	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.nfs.review-cluster.node-a", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.nfs.review-cluster.export-vol.deadbeef", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.nfs.review-cluster.node-gone", EntityType: "client", KeyType: "aes"},
			{EntityName: "client.nfs.dotted.cluster.node-a", EntityType: "client", KeyType: "aes"},
		}, nil
	}
	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: db}}

	// The server placement credential of a running NFS service is valid.
	entry, err := validateSingleClientTarget(ctx, state, "client.nfs.review-cluster.node-a")
	require.NoError(t, err)
	assert.Equal(t, "client.nfs.review-cluster.node-a", entry.EntityName)

	// A dotted cluster ID is matched whole, not truncated at the first dot.
	entry, err = validateSingleClientTarget(ctx, state, "client.nfs.dotted.cluster.node-a")
	require.NoError(t, err)
	assert.Equal(t, "client.nfs.dotted.cluster.node-a", entry.EntityName)

	// The export credential names no member and must be refused as unmanaged
	// instead of demanding deployment from a member named after the hash.
	_, err = validateSingleClientTarget(ctx, state, "client.nfs.review-cluster.export-vol.deadbeef")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not managed by MicroCeph")
	assert.Contains(t, err.Error(), "must be rotated manually")

	// A server credential whose placement no longer exists is unmanaged too.
	_, err = validateSingleClientTarget(ctx, state, "client.nfs.review-cluster.node-gone")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not managed by MicroCeph")
}

func TestDeployClientKeyringsOwnership(t *testing.T) {
	// Sandbox the snap paths.
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "current", "conf", "ganesha"), 0755))

	origConsumes := memberConsumesEntityFunc
	origRestart := snapRestartFunc
	origCheckActive := snapCheckActiveFunc
	defer func() {
		memberConsumesEntityFunc = origConsumes
		snapRestartFunc = origRestart
		snapCheckActiveFunc = origCheckActive
	}()

	// memberConsumesEntity real logic drives the gating; use the real function.
	memberConsumesEntityFunc = memberConsumesEntity
	snapRestartFunc = func(service string, isReload bool) error {
		return nil
	}
	snapCheckActiveFunc = func(service string) error {
		return nil
	}

	secret := "AQB0ZXN0c2VjcmV0AQIDBAUGBwgJCgsMDQ4PAA=="
	ganeshaKeyring := filepath.Join(tmpDir, "current", "conf", "ganesha", "keyring")
	// Node A already holds its own NFS keyring (the reported reproduction:
	// rotating node B's identity must not replace it with a section for
	// node B).
	nodeAKeyring := "[client.nfs.abc-123.node-a]\n\tkey = AQBub2RlYWtleQIDBAUGBwgJCgsMDQ4PAA==\n"
	require.NoError(t, os.WriteFile(ganeshaKeyring, []byte(nodeAKeyring), 0600))

	// Rotating node B's identity on node A must not touch node A's ganesha
	// keyring (the reported NFS ownership bug).
	deployed, err := DeployClientKeyrings(context.Background(), nil, "node-a",
		map[string]string{"client.nfs.abc-123.node-b": secret}, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, deployed)
	content, err := os.ReadFile(ganeshaKeyring)
	require.NoError(t, err)
	assert.Equal(t, nodeAKeyring, string(content), "node A's ganesha keyring must be untouched by node B's entity")

	// Node B deploys its own identity.
	deployed, err = DeployClientKeyrings(context.Background(), nil, "node-b",
		map[string]string{"client.nfs.abc-123.node-b": secret}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"client.nfs.abc-123.node-b"}, deployed)
	content, err = os.ReadFile(ganeshaKeyring)
	require.NoError(t, err)
	assert.Contains(t, string(content), secret)
}

// The reviewer scenario end-to-end on the real local activation path: the
// gateways share client.radosgw.gateway, and only the OTHER member's gateway
// opened a new session after the reload. The fresh global ID alone must not
// confirm this member's activation — the session's source address ties it to
// the member its daemon runs on.
func TestDeployClientKeyringsActivationRequiresLocalSession(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("SNAP_COMMON", tmpDir)
	t.Setenv("SNAP_DATA", filepath.Join(tmpDir, "current"))

	origSessions := getClientSessionsFunc
	origRestart := snapRestartFunc
	origCheckActive := snapCheckActiveFunc
	origLocalAddrs := localIPAddrsFunc
	origTimeout := sessionUptakeTimeout
	origInterval := sessionUptakePollInterval
	defer func() {
		getClientSessionsFunc = origSessions
		snapRestartFunc = origRestart
		snapCheckActiveFunc = origCheckActive
		localIPAddrsFunc = origLocalAddrs
		sessionUptakeTimeout = origTimeout
		sessionUptakePollInterval = origInterval
	}()
	sessionUptakeTimeout = 200 * time.Millisecond
	sessionUptakePollInterval = time.Millisecond

	localIPAddrsFunc = func() (map[string]bool, error) {
		return map[string]bool{"192.0.2.10": true}, nil
	}
	// Fresh sessions appear only after the reload, as on a live cluster: a
	// session visible in the pre-reload snapshot is (correctly) excluded.
	reloaded := false
	snapRestartFunc = func(service string, isReload bool) error {
		assert.Equal(t, "rgw", service)
		assert.True(t, isReload)
		reloaded = true
		return nil
	}
	snapCheckActiveFunc = func(service string) error {
		return nil
	}

	entity := "client.radosgw.gateway"
	stale := ClientSessionInfo{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4100, SourceAddr: "192.0.2.10"}

	// Only the other member's gateway minted a fresh session: activation
	// must NOT succeed on the strength of that foreign session.
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		if !reloaded {
			return []ClientSessionInfo{stale}, nil
		}
		return []ClientSessionInfo{
			stale,
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4101, SourceAddr: "192.0.2.11"},
		}, nil
	}
	deployed, err := DeployClientKeyrings(context.Background(), nil, "node-a", nil, nil, []string{entity})
	require.Error(t, err)
	assert.Empty(t, deployed)
	assert.Contains(t, err.Error(), "credential uptake")

	// The reloaded local gateway's own session confirms activation.
	reloaded = false
	getClientSessionsFunc = func(ctx context.Context) ([]ClientSessionInfo, error) {
		if !reloaded {
			return []ClientSessionInfo{stale}, nil
		}
		return []ClientSessionInfo{
			stale,
			{EntityName: entity, Open: true, Authenticated: true, GlobalID: 4101, SourceAddr: "192.0.2.10"},
		}, nil
	}
	deployed, err = DeployClientKeyrings(context.Background(), nil, "node-a", nil, nil, []string{entity})
	require.NoError(t, err)
	assert.Equal(t, []string{entity}, deployed)
}

func TestWaitLoopsBoundedOnHungSubprocess(t *testing.T) {
	origBound := cephCallTimeout
	origQuorum := getMonQuorumNamesFunc
	origMGR := mgrActiveOrStandbyFunc
	origMDS := mdsUpFunc
	origOSD := isOSDUpFunc
	defer func() {
		cephCallTimeout = origBound
		getMonQuorumNamesFunc = origQuorum
		mgrActiveOrStandbyFunc = origMGR
		mdsUpFunc = origMDS
		isOSDUpFunc = origOSD
	}()

	// Shrink the per-call bound so the test stays fast; the reported hang was
	// an unbounded subprocess under the rotation's background context.
	cephCallTimeout = 50 * time.Millisecond

	// Simulate a hung ceph CLI (e.g. 'mon stat' blocked on lost quorum): the
	// check only returns when its context is cancelled.
	hung := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	getMonQuorumNamesFunc = func(ctx context.Context) ([]string, error) {
		return nil, hung(ctx)
	}
	mgrActiveOrStandbyFunc = func(ctx context.Context, member string) (bool, error) {
		return false, hung(ctx)
	}
	mdsUpFunc = func(ctx context.Context, mdsName string) (bool, error) {
		return false, hung(ctx)
	}
	isOSDUpFunc = func(ctx context.Context, osdID int64) (bool, error) {
		return false, hung(ctx)
	}

	// Each wait must return after its (tiny) readiness budget instead of
	// blocking forever inside the hung subprocess call.
	start := time.Now()
	err := waitForMonQuorum(context.Background(), "node-a", 10*time.Millisecond)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not rejoin quorum within")
	assert.Less(t, elapsed, 5*time.Second, "the wait must not block on a hung subprocess")

	start = time.Now()
	err = waitForMGRReady(context.Background(), "node-a", 10*time.Millisecond)
	elapsed = time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not become ready within")
	assert.Less(t, elapsed, 5*time.Second, "the wait must not block on a hung subprocess")

	start = time.Now()
	err = waitForMDSReady(context.Background(), "node-a", 10*time.Millisecond)
	elapsed = time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not become ready within")
	assert.Less(t, elapsed, 5*time.Second, "the wait must not block on a hung subprocess")

	start = time.Now()
	err = waitForOSDUp(context.Background(), 0, 10*time.Millisecond)
	elapsed = time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not come up within")
	assert.Less(t, elapsed, 5*time.Second, "the wait must not block on a hung subprocess")
}

func TestWaitLoopsAbortOnCancelledRotation(t *testing.T) {
	origBound := cephCallTimeout
	origQuorum := getMonQuorumNamesFunc
	defer func() {
		cephCallTimeout = origBound
		getMonQuorumNamesFunc = origQuorum
	}()

	cephCallTimeout = 50 * time.Millisecond
	getMonQuorumNamesFunc = func(ctx context.Context) ([]string, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	// A cancelled rotation context (--abort, or the lock heartbeat lost) must
	// unblock the wait immediately instead of waiting out the budget.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := waitForMonQuorum(ctx, "node-a", time.Minute)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, 5*time.Second, "cancellation must unblock the wait")
}

// blockingRunner simulates a ceph CLI invocation that hangs (e.g. 'mon stat'
// blocked on lost quorum) and only unblocks when its context is cancelled.
type blockingRunner struct{}

func (b *blockingRunner) RunCommand(name string, arg ...string) (string, error) {
	return "", fmt.Errorf("not used")
}

func (b *blockingRunner) RunCommandContext(ctx context.Context, name string, arg ...string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestReadinessStageBoundedOnHungSubprocess(t *testing.T) {
	origBound := cephCallTimeout
	origMonmap := getMonmapNamesFunc
	origQuorum := getMonQuorumNamesFunc
	origExec := common.ProcessExec
	defer func() {
		cephCallTimeout = origBound
		getMonmapNamesFunc = origMonmap
		getMonQuorumNamesFunc = origQuorum
		common.ProcessExec = origExec
	}()

	// The report's smoke: a tiny readiness budget with a hung subprocess must
	// return at the per-call bound, not block until some outside deadline.
	cephCallTimeout = 50 * time.Millisecond

	// checkMonQuorumReady: both mon queries hang.
	hung := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	getMonmapNamesFunc = func(ctx context.Context) ([]string, error) {
		return nil, hung(ctx)
	}
	getMonQuorumNamesFunc = func(ctx context.Context) ([]string, error) {
		return nil, hung(ctx)
	}

	start := time.Now()
	err := checkMonQuorumReady(context.Background())
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get monitor map")
	assert.Less(t, elapsed, 5*time.Second, "the readiness check must not block on a hung subprocess")

	// checkCipherCompatibility: the mon feature query hangs via the real
	// subprocess runner path.
	common.ProcessExec = &blockingRunner{}
	err = checkCipherCompatibility(context.Background(), "aes256k")
	elapsed = time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch monitor features")
	assert.Less(t, elapsed, 5*time.Second, "the readiness check must not block on a hung subprocess")
}

func TestRunAuthRotationPipelineFailurePersistSurvivesCancellation(t *testing.T) {
	origReadiness := checkAuthRotationReadinessFunc
	defer func() { checkAuthRotationReadinessFunc = origReadiness }()

	// The report's scenario: the lock heartbeat failed and cancelled the
	// rotation context; the interrupted stage returns and the outcome must
	// still be persisted — on a fresh bounded context, not the cancelled one,
	// or the record would stay in_progress with status describing a live run.
	checkAuthRotationReadinessFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		return fmt.Errorf("mon unreachable")
	}

	// Capture every database transaction's context error at call time: stage
	// writes run on the (cancelled) rotation context, the outcome persist
	// must run on a context that is still live when the transaction starts.
	var txErrs []error
	mockDB := &mocks.MockDB{TxFn: func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
		txErrs = append(txErrs, ctx.Err())
		// Do not run f: it would execute SQL against a fake tx. The invocation
		// itself is what this wiring test asserts.
		return nil
	}}
	state := &mocks.StateInterface{}
	state.On("ClusterState").Return(&mocks.MockState{ClusterName: "node-a", DBObj: mockDB}).Maybe()

	rec := &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageReadiness,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rec, err := runAuthRotationPipeline(ctx, state, rec, "aes256k", func() int64 { return 1234 })
	require.Error(t, err)
	assert.Equal(t, database.AuthRotationStateFailed, rec.State)
	assert.Contains(t, rec.Detail, "readiness check failed")

	// The outcome persist must have run on a fresh, bounded, uncancelled
	// context — at least one transaction after the cancelled stage writes.
	// The last transaction is the outcome persist: its context must still be
	// live when it starts (persistRotationRecord's own cancel happens after
	// the transaction, so the error is captured inside the callback).
	require.NotEmpty(t, txErrs)
	assert.Nil(t, txErrs[len(txErrs)-1],
		"the failure outcome must be persisted on a fresh context, not the cancelled rotation context")
}

func TestRunSingleClientRotationFailurePersistSurvivesCancellation(t *testing.T) {
	origAdmin := rotateAdminKeyFunc
	defer func() { rotateAdminKeyFunc = origAdmin }()

	// Single-client failure branch with the rotation context already
	// cancelled (heartbeat lost): the blocked outcome must still be recorded.
	rotateAdminKeyFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		return fmt.Errorf("mon unreachable")
	}

	var txErrs []error
	mockDB := &mocks.MockDB{TxFn: func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
		txErrs = append(txErrs, ctx.Err())
		return nil
	}}
	state := &mocks.StateInterface{}
	state.On("ClusterState").Return(&mocks.MockState{ClusterName: "node-a", DBObj: mockDB}).Maybe()

	rec := &database.AuthRotationRecord{
		TargetKeyType: "aes256k",
		State:         database.AuthRotationStateInProgress,
		Stage:         database.AuthRotationStageProtectAdmin,
		ClientName:    "client.admin",
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := runSingleClientRotation(ctx, state, rec, "client.admin", "aes256k", func() int64 { return 1234 })
	require.Error(t, err)
	assert.Equal(t, database.AuthRotationStateBlocked, rec.State)
	assert.Contains(t, rec.Blocker, "mon unreachable")

	require.NotEmpty(t, txErrs)
	assert.Nil(t, txErrs[len(txErrs)-1],
		"the failure outcome must be persisted on a fresh context, not the cancelled rotation context")
}

func TestBuildAuthStatusRecordErrors(t *testing.T) {
	origDump := dumpAuthKeysFunc
	defer func() { dumpAuthKeysFunc = origDump }()
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{}, nil
	}

	// 1. A database read failure must surface as an error: a stateless
	//    response would be treated as terminal by the CLI's poll and reported
	//    as a completed rotation while the rotation may still be running.
	readFailed := &mocks.MockDB{TxFn: func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
		return fmt.Errorf("database unavailable")
	}}
	state := &mocks.StateInterface{}
	state.On("ClusterState").Return(&mocks.MockState{ClusterName: "node-a", DBObj: readFailed}).Maybe()

	_, err := BuildAuthStatus(context.Background(), state)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read auth rotation record")

	// 2. A transaction that succeeds without yielding a state must not pass
	//    as a usable status either.
	emptyRead := &mocks.MockDB{TxFn: func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
		// Simulate a read that "succeeded" without populating the state.
		return nil
	}}
	state2 := &mocks.StateInterface{}
	state2.On("ClusterState").Return(&mocks.MockState{ClusterName: "node-a", DBObj: emptyRead}).Maybe()

	_, err = BuildAuthStatus(context.Background(), state2)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "returned no state")
}

// The saved record — including a blocker naming the admin recovery path —
// must survive a failed live Ceph query (the reviewer scenario): the status
// shows the record and marks the live inventory unavailable instead of
// erroring out and hiding the recovery instructions.
func TestBuildAuthStatusPreservesSavedBlockerWhenCephUnavailable(t *testing.T) {
	origDump := dumpAuthKeysFunc
	origHealth := getAuthHealthWarningsFunc
	defer func() {
		dumpAuthKeysFunc = origDump
		getAuthHealthWarningsFunc = origHealth
	}()

	ctx := mcTypes.ContextWithLogger(context.Background())
	db := &sqliteTxAdapter{db: newAuthRotationSQLiteDB(t)}
	saved := database.AuthRotationRecord{
		State:         database.AuthRotationStateBlocked,
		Stage:         database.AuthRotationStageProtectAdmin,
		TargetKeyType: "aes256k",
		Blocker:       "Recover access using /var/snap/microceph/common/admin-recovery.keyring",
		Detail:        "Admin credential recovery is required before continuing",
	}
	err := db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return database.SetAuthRotation(ctx, tx, saved)
	})
	require.NoError(t, err)

	monitorUnavailable := fmt.Errorf("Ceph monitor unavailable")
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return nil, monitorUnavailable
	}
	getAuthHealthWarningsFunc = func(ctx context.Context) (AuthHealthWarnings, error) {
		return AuthHealthWarnings{}, monitorUnavailable
	}

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: db}}
	status, err := BuildAuthStatus(ctx, state)
	require.NoError(t, err, "a failed live query must not discard the saved record")
	assert.Equal(t, saved.State, status.State)
	assert.Equal(t, saved.Stage, status.Stage)
	assert.Equal(t, saved.Blocker, status.Blocker)
	assert.Equal(t, saved.TargetKeyType, status.TargetKeyType)
	assert.Equal(t, saved.Detail, status.Detail)
	assert.Empty(t, status.ClientDistribution)
	assert.Empty(t, status.ServiceDistribution)
	assert.Equal(t, "blocked", status.Status)
	assert.Contains(t, status.InventoryError, "live key inventory unavailable")

	// A non-blocked record with a failed live query says so instead of
	// deriving a misleading distribution-based status.
	require.NoError(t, db.Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rec := saved
		rec.State = database.AuthRotationStateInProgress
		rec.Blocker = ""
		return database.SetAuthRotation(ctx, tx, rec)
	}))
	status, err = BuildAuthStatus(ctx, state)
	require.NoError(t, err)
	assert.Equal(t, "live key inventory unavailable", status.Status)
	assert.NotEmpty(t, status.InventoryError)
}

// The counterpart: a failed RECORD read must stay fatal — a stateless
// response would be treated as terminal by the CLI's poll, and falling back
// to a live-only answer would hide a rotation in progress.
func TestBuildAuthStatusKeepsRecordReadFailureFatal(t *testing.T) {
	ctx := mcTypes.ContextWithLogger(context.Background())
	db := newAuthRotationSQLiteDB(t)
	_, err := db.ExecContext(ctx, "DELETE FROM auth_rotation WHERE id = 1")
	require.NoError(t, err)

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: &sqliteTxAdapter{db: db}}}
	_, err = BuildAuthStatus(ctx, state)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// sqliteTxAdapter adapts a *sql.DB to the microcluster DB interface, running
// each Transaction on its own sql.Tx. Used to exercise the detached rotation
// path (which requires a working database) against in-memory SQLite.
type sqliteTxAdapter struct {
	mcTypes.DB
	db *sql.DB
}

func (a *sqliteTxAdapter) Transaction(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
	// Mirror microcluster's transaction contract: its query.Retry requires a
	// logger in the context and fails with "Logger does not exist on
	// context" otherwise. Enforcing that here keeps the detached rotation
	// paths honest about the contexts they build.
	if ctx.Value(mcTypes.CtxLogger) == nil {
		return fmt.Errorf("Logger does not exist on context")
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// newAuthRotationSQLiteDB opens an in-memory SQLite database with the
// auth_rotation schema applied, for tests that exercise the detached
// rotation path.
// newNFSSchemaSQLiteDB extends the auth-rotation sqlite DB with the actual
// grouped-services schema (SchemaExtensions[5] is schemaUpdate6:
// service_groups + grouped_services) and a minimal core_cluster_members for
// the mapper's joins, so NFS placements are exercised through their real
// database representation — NFSServicePlacement.DbUpdate — rather than
// mocked service queries.
func newNFSSchemaSQLiteDB(t *testing.T, members ...string) *sql.DB {
	t.Helper()

	db := newAuthRotationSQLiteDB(t)
	_, err := db.Exec(`CREATE TABLE core_cluster_members (id INTEGER PRIMARY KEY, name TEXT NOT NULL);`)
	require.NoError(t, err)
	for i, member := range members {
		_, err = db.Exec(`INSERT INTO core_cluster_members (id, name) VALUES (?, ?)`, i+1, member)
		require.NoError(t, err)
	}

	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, database.SchemaExtensions[5](context.Background(), tx))
	require.NoError(t, tx.Commit())

	// The mapper's grouped-services statements resolve through microcluster's
	// global prepared-statement registry, which the daemon populates at
	// startup; do the same here (skipping statements for tables this minimal
	// schema does not have).
	require.NoError(t, mcDB.PrepareStmts(db, true))

	return db
}

func newAuthRotationSQLiteDB(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	// A single connection keeps the :memory: database shared across handles.
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Ping())

	// The last schema extension creates the auth_rotation table.
	applyAuthRotation := database.SchemaExtensions[len(database.SchemaExtensions)-1]
	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, applyAuthRotation(context.Background(), tx))
	require.NoError(t, tx.Commit())

	return db
}

func TestExecuteAuthRotationReturnsIndependentSnapshot(t *testing.T) {
	db := newAuthRotationSQLiteDB(t)

	origResolve := resolveTargetKeyTypeFunc
	origDump := dumpAuthKeysFunc
	origAdmin := rotateAdminKeyFunc
	origCipherCompat := checkCipherCompatibilityFunc
	defer func() {
		resolveTargetKeyTypeFunc = origResolve
		dumpAuthKeysFunc = origDump
		rotateAdminKeyFunc = origAdmin
		checkCipherCompatibilityFunc = origCipherCompat
	}()

	resolveTargetKeyTypeFunc = func(ctx context.Context, requestedType string) (string, error) {
		return "aes256k", nil
	}
	checkCipherCompatibilityFunc = func(ctx context.Context, targetKeyType string) error {
		return nil
	}
	dumpAuthKeysFunc = func(ctx context.Context) ([]AuthKeyEntry, error) {
		return []AuthKeyEntry{
			{EntityName: "client.admin", EntityType: "client", KeyType: "aes"},
		}, nil
	}

	// The worker rotates the admin key while the test holds the returned
	// snapshot; releasing it lets the worker finish.
	workerRotating := make(chan struct{})
	release := make(chan struct{})
	rotateAdminKeyFunc = func(ctx context.Context, s interfaces.StateInterface, targetKeyType string) error {
		close(workerRotating)
		<-release
		return nil
	}

	state := interfaces.CephState{State: &mocks.MockState{ClusterName: "node-a", DBObj: &sqliteTxAdapter{db: db}}}

	rec, err := ExecuteAuthRotation(mcTypes.ContextWithLogger(context.Background()), state, "aes256k", "client.admin")
	require.NoError(t, err)

	// The worker is mid-rotation and has already advanced the original
	// record's stage (setStage persisted protect_admin); the returned record
	// must still carry the initialized values, proving it is an independent
	// snapshot rather than the worker's mutated record.
	<-workerRotating
	assert.Equal(t, database.AuthRotationStateInProgress, rec.State)
	assert.Equal(t, database.AuthRotationStageReadiness, rec.Stage,
		"the response must be the initialized snapshot, not the worker's mutated record")
	assert.Equal(t, "client.admin", rec.ClientName)
	assert.Equal(t, "aes256k", rec.TargetKeyType)

	// Let the worker finish and confirm its outcome landed in the database.
	close(release)
	require.Eventually(t, func() bool {
		var stateStr string
		err := db.QueryRow(`SELECT state FROM auth_rotation WHERE id = 1`).Scan(&stateStr)
		return err == nil && stateStr == database.AuthRotationStateCompleted
	}, 5*time.Second, 10*time.Millisecond)
}
