package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/canonical/microcluster/v3/microcluster"
	mcTypes "github.com/canonical/microcluster/v3/microcluster/types"
	"github.com/spf13/cobra"
)

// clusterRemoveTimeout bounds a whole cluster member removal.
//
// While removing a member the daemon contacts it more than once, and waits up to 30 seconds each
// time for an answer. Without a deadline of our own, microcluster also gives this client 30
// seconds, so it would hang up while the daemon is still waiting for a member that does not
// respond. The daemon then abandons the removal halfway, even if it is forced.
const clusterRemoveTimeout = 5 * time.Minute

// getClusterMembersFunc lists the cluster members. It is a variable so tests can override it.
var getClusterMembersFunc = func(ctx context.Context, m *microcluster.MicroCluster) ([]mcTypes.ClusterMember, error) {
	return m.GetClusterMembers(ctx)
}

// removeClusterMemberFunc removes a cluster member. It is a variable so tests can override it.
var removeClusterMemberFunc = func(ctx context.Context, m *microcluster.MicroCluster, name string, address string, force bool) error {
	return m.RemoveClusterMember(ctx, name, address, force)
}

type cmdClusterRemove struct {
	common  *CmdControl
	cluster *cmdCluster

	flagForce bool
}

func (c *cmdClusterRemove) Command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remove <NAME>",
		Short: "Removes a server from the cluster",
		Args:  cobra.ExactArgs(1),
		RunE:  c.Run,
	}

	cmd.Flags().BoolVarP(&c.flagForce, "force", "f", false, "Forcibly remove the cluster member")

	return cmd
}

func (c *cmdClusterRemove) Run(cmd *cobra.Command, args []string) error {
	m, err := microcluster.App(microcluster.Args{StateDir: c.common.FlagStateDir})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), clusterRemoveTimeout)
	defer cancel()

	members, err := getClusterMembersFunc(ctx, m)
	if err != nil {
		return err
	}

	for _, member := range members {
		if member.Name == args[0] {
			err = removeClusterMemberFunc(ctx, m, member.Name, member.Address.String(), c.flagForce)
			if err != nil {
				return explainRemoveError(err, member.Name, c.flagForce)
			}

			return nil
		}
	}

	return fmt.Errorf("cluster member %q not found", args[0])
}

// explainRemoveError adds a way forward to a forced removal that timed out. A daemon that is not
// the database leader forwards the removal to the leader and waits only 30 seconds for it, whatever
// deadline this client has. The same command completes when it is run on the leader.
func explainRemoveError(err error, name string, force bool) error {
	// The timeout may have happened in the daemon, in which case only its text reaches us.
	timedOut := strings.Contains(err.Error(), context.DeadlineExceeded.Error())
	if !force || !timedOut {
		return err
	}

	return fmt.Errorf("timed out removing cluster member %q, run the command again on another cluster member: %w", name, err)
}
