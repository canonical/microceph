package ceph

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/canonical/microceph/microceph/database"
	"github.com/stretchr/testify/assert"
)

// mockJoinHostTagStore tracks host tags in memory for join testing.
type mockJoinHostTagStore struct {
	tags []database.HostTag
}

func newMockJoinHostTagStore(tags ...database.HostTag) *mockJoinHostTagStore {
	return &mockJoinHostTagStore{tags: tags}
}

func (m *mockJoinHostTagStore) getAll(_ context.Context, _ *sql.Tx, _ ...database.HostTagFilter) ([]database.HostTag, error) {
	return m.tags, nil
}

func (m *mockJoinHostTagStore) create(_ context.Context, _ *sql.Tx, object database.HostTag) (int64, error) {
	for _, tag := range m.tags {
		if tag.Member == object.Member && tag.Key == object.Key {
			return -1, fmt.Errorf("duplicate key")
		}
	}
	m.tags = append(m.tags, object)
	return int64(len(m.tags)), nil
}

func (m *mockJoinHostTagStore) exists(_ context.Context, _ *sql.Tx, member string, key string) (bool, error) {
	for _, tag := range m.tags {
		if tag.Member == member && tag.Key == key {
			return true, nil
		}
	}
	return false, nil
}

// withMockJoinStore swaps the package-level DB functions for mock versions,
// returning a restore function.
func withMockJoinStore(store *mockJoinHostTagStore) func() {
	origGetAll := getHostTags
	origCreate := joinCreateHostTag
	origExists := joinHostTagExists
	getHostTags = store.getAll
	joinCreateHostTag = store.create
	joinHostTagExists = store.exists
	return func() {
		getHostTags = origGetAll
		joinCreateHostTag = origCreate
		joinHostTagExists = origExists
	}
}

func TestValidateJoinAZSuccess(t *testing.T) {
	// Existing nodes have AZs, joining with an AZ should succeed.
	store := newMockJoinHostTagStore(
		database.HostTag{Member: "node0", Key: "availability-zone", Value: "az-0"},
	)
	defer withMockJoinStore(store)()

	err := validateJoinAZ(context.Background(), nil, "az-1")
	assert.NoError(t, err)
}

func TestValidateJoinAZNoAZWhenNoneExist(t *testing.T) {
	// No existing AZs, joining without an AZ should succeed (no-op).
	store := newMockJoinHostTagStore()
	defer withMockJoinStore(store)()

	err := validateJoinAZ(context.Background(), nil, "")
	assert.NoError(t, err)
}

func TestValidateJoinAZRejectsEmptyWhenOthersSet(t *testing.T) {
	// Existing nodes have AZs, joining without an AZ should fail.
	store := newMockJoinHostTagStore(
		database.HostTag{Member: "node0", Key: "availability-zone", Value: "az-0"},
	)
	defer withMockJoinStore(store)()

	err := validateJoinAZ(context.Background(), nil, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "mixed empty availability zones")
	assert.Contains(t, err.Error(), "without an associated availability zone")
}

func TestValidateJoinAZRejectsSetWhenOthersEmpty(t *testing.T) {
	// No existing AZs, joining with an AZ should fail.
	store := newMockJoinHostTagStore()
	defer withMockJoinStore(store)()

	err := validateJoinAZ(context.Background(), nil, "az-1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "mixed empty availability zones")
	assert.Contains(t, err.Error(), "existing hosts do not have an availability zone")
}

func TestValidateJoinAZRejectsInvalidName(t *testing.T) {
	store := newMockJoinHostTagStore(
		database.HostTag{Member: "node0", Key: "availability-zone", Value: "az-0"},
	)
	defer withMockJoinStore(store)()

	// Spaces are not valid CRUSH bucket names.
	err := validateJoinAZ(context.Background(), nil, "az 1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid availability zone name")

	// Slashes are not valid.
	err = validateJoinAZ(context.Background(), nil, "az/1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid availability zone name")
}

func TestSetJoinAZCreatesTag(t *testing.T) {
	store := newMockJoinHostTagStore()
	defer withMockJoinStore(store)()

	err := setJoinAZ(context.Background(), nil, "node1", "az-1")
	assert.NoError(t, err)

	// Check the new entry was created.
	found := false
	for _, tag := range store.tags {
		if tag.Member == "node1" && tag.Key == "availability-zone" && tag.Value == "az-1" {
			found = true
		}
	}
	assert.True(t, found, "expected availability-zone host tag for node1 to be created")
}

func TestSetJoinAZRetryIsNoop(t *testing.T) {
	// Pre-populate to simulate a retry after a partial join failure.
	store := newMockJoinHostTagStore(
		database.HostTag{Member: "node1", Key: "availability-zone", Value: "az-1"},
	)
	defer withMockJoinStore(store)()

	err := setJoinAZ(context.Background(), nil, "node1", "az-1")
	assert.NoError(t, err)
	assert.Len(t, store.tags, 1, "no duplicate tag should be created")
}

func TestSetJoinAZEmptyIsNoop(t *testing.T) {
	store := newMockJoinHostTagStore()
	defer withMockJoinStore(store)()

	err := setJoinAZ(context.Background(), nil, "node1", "")
	assert.NoError(t, err)
	assert.Len(t, store.tags, 0, "no host tags should be created")
}

func TestIsSingleAddressNetwork(t *testing.T) {
	tests := []struct {
		name    string
		subnets string
		want    bool
	}{
		{name: "ipv4 host prefix", subnets: "10.15.15.51/32", want: true},
		{name: "ipv6 host prefix", subnets: "fd00::51/128", want: true},
		{name: "several host prefixes", subnets: "10.15.15.51/32, fd00::51/128", want: true},
		{name: "ipv4 subnet", subnets: "10.15.15.0/24", want: false},
		{name: "ipv6 subnet", subnets: "fd00::/64", want: false},
		{name: "host prefix and subnet", subnets: "10.15.15.51/32,10.16.0.0/16", want: false},
		{name: "empty", subnets: "", want: false},
		{name: "invalid", subnets: "not-a-cidr", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isSingleAddressNetwork(tt.subnets))
		})
	}
}

func TestJoinPublicNetworkHintSingleAddress(t *testing.T) {
	hint := joinPublicNetworkHint("10.15.15.51/32")
	assert.Contains(t, hint, "public network 10.15.15.51/32 only holds a single address")
	assert.Contains(t, hint, "--public-network")
}

func TestJoinPublicNetworkHintSubnet(t *testing.T) {
	hint := joinPublicNetworkHint("10.15.15.0/24")
	assert.Contains(t, hint, "every member needs an address on public network 10.15.15.0/24")
	assert.NotContains(t, hint, "single address")
	assert.Contains(t, hint, "--public-network")
}
