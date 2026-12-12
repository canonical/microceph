package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/canonical/microcluster/v3/microcluster"
	mcTypes "github.com/canonical/microcluster/v3/microcluster/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// daemonStepTimeout is how long the daemon waits for an answer each time it contacts the member
// that is being removed.
const daemonStepTimeout = 30 * time.Second

// removeMemberCall records one removal request the command sent to the daemon.
type removeMemberCall struct {
	name    string
	address string
	force   bool
}

// stubClusterRemove replaces the daemon calls of "cluster remove" for the test. The cluster has the
// members node1 and node2, and a removal returns err. It records the removals and the time each
// daemon call was given to complete.
func stubClusterRemove(t *testing.T, err error) (*[]removeMemberCall, *[]time.Duration) {
	t.Helper()

	calls := []removeMemberCall{}
	budgets := []time.Duration{}
	recordBudget := func(ctx context.Context) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "without a deadline microcluster falls back to 30 seconds")
		budgets = append(budgets, time.Until(deadline))
	}

	origMembers := getClusterMembersFunc
	origRemove := removeClusterMemberFunc
	t.Cleanup(func() {
		getClusterMembersFunc = origMembers
		removeClusterMemberFunc = origRemove
	})

	getClusterMembersFunc = func(ctx context.Context, _ *microcluster.MicroCluster) ([]mcTypes.ClusterMember, error) {
		recordBudget(ctx)

		members := []mcTypes.ClusterMember{}
		for name, address := range map[string]string{"node1": "10.0.0.1:7443", "node2": "10.0.0.2:7443"} {
			addrPort, parseErr := mcTypes.ParseAddrPort(address)
			require.NoError(t, parseErr)
			members = append(members, mcTypes.ClusterMember{
				ClusterMemberLocal: mcTypes.ClusterMemberLocal{Name: name, Address: addrPort},
			})
		}

		return members, nil
	}
	removeClusterMemberFunc = func(ctx context.Context, _ *microcluster.MicroCluster, name string, address string, force bool) error {
		recordBudget(ctx)
		calls = append(calls, removeMemberCall{name: name, address: address, force: force})
		return err
	}

	return &calls, &budgets
}

// TestClusterRemoveSendsTheMember checks that the command removes the named member by its address
// and passes --force on.
func TestClusterRemoveSendsTheMember(t *testing.T) {
	calls, _ := stubClusterRemove(t, nil)

	_, err := executeRoot("cluster", "remove", "node2", "--state-dir", t.TempDir())
	require.NoError(t, err)

	_, err = executeRoot("cluster", "remove", "node2", "--force", "--state-dir", t.TempDir())
	require.NoError(t, err)

	assert.Equal(t, []removeMemberCall{
		{name: "node2", address: "10.0.0.2:7443", force: false},
		{name: "node2", address: "10.0.0.2:7443", force: true},
	}, *calls)
}

// TestClusterRemoveOutlastsAnUnreachableMember checks that the command does not hang up while the
// daemon waits for a member that never answers. The daemon runs the pre-remove hook, updates the
// truststore, resets the member and runs the post-remove hook, each with its own timeout.
func TestClusterRemoveOutlastsAnUnreachableMember(t *testing.T) {
	_, budgets := stubClusterRemove(t, nil)

	_, err := executeRoot("cluster", "remove", "node2", "--force", "--state-dir", t.TempDir())
	require.NoError(t, err)

	require.Len(t, *budgets, 2)
	for _, budget := range *budgets {
		assert.Greater(t, budget, 4*daemonStepTimeout)
	}
}

// TestClusterRemoveUnknownMember checks that an unknown name fails without asking for a removal.
func TestClusterRemoveUnknownMember(t *testing.T) {
	calls, _ := stubClusterRemove(t, nil)

	_, err := executeRoot("cluster", "remove", "node9", "--state-dir", t.TempDir())
	assert.ErrorContains(t, err, `cluster member "node9" not found`)
	assert.Empty(t, *calls)
}

// TestClusterRemoveErrors checks that only a forced removal that timed out gets the advice to run
// the command on another member, and that the error from the daemon is always kept.
func TestClusterRemoveErrors(t *testing.T) {
	const advice = "run the command again on another cluster member"

	tests := []struct {
		name       string
		err        error
		force      bool
		wantAdvice bool
	}{
		{"forced, client timeout", context.DeadlineExceeded, true, true},
		{"forced, daemon timeout", errors.New(`Delete "https://10.0.0.1:7443/core/1.0/cluster/node2": context deadline exceeded`), true, true},
		{"forced, other error", errors.New("Cannot leave a cluster with 1 members"), true, false},
		{"not forced, timeout", context.DeadlineExceeded, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubClusterRemove(t, tt.err)

			args := []string{"cluster", "remove", "node2", "--state-dir", t.TempDir()}
			if tt.force {
				args = append(args, "--force")
			}

			_, err := executeRoot(args...)
			require.ErrorIs(t, err, tt.err)
			if tt.wantAdvice {
				assert.ErrorContains(t, err, advice)
			} else {
				assert.NotContains(t, err.Error(), advice)
			}
		})
	}
}
