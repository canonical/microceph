// Package client provides a full Go API client.
package client

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/microceph/microceph/clilogger"
	mcTypes "github.com/canonical/microcluster/v3/microcluster/types"

	"github.com/canonical/microceph/microceph/api/types"
)

// GetServices returns the list of configured ceph services.
func GetServices(ctx context.Context, c mcTypes.Client) (types.Services, error) {
	queryCtx, cancel := context.WithTimeout(ctx, time.Second*5)
	defer cancel()

	services := types.Services{}

	err := c.Query(queryCtx, "GET", types.ExtendedPathPrefix, &api.NewURL().Path("services").URL, nil, &services)
	if err != nil {
		return nil, fmt.Errorf("failed listing services: %w", err)
	}

	return services, nil
}

// DeleteService requests MicroCeph deconfigures a service on a given target node.
func DeleteService(ctx context.Context, c mcTypes.Client, target string, service string) error {
	queryCtx, cancel := context.WithTimeout(ctx, time.Second*120)
	defer cancel()

	// Send this request to target.
	c = c.UseTarget(target)

	err := c.Query(queryCtx, "DELETE", types.ExtendedPathPrefix, &api.NewURL().Path("services", service).URL, nil, nil)
	if err != nil {
		return fmt.Errorf("failed disabling service %s: %w", service, err)
	}

	return nil
}

// DeleteNFSService requests MicroCeph to deconfigure the NFS service on a given target node.
func DeleteNFSService(ctx context.Context, c mcTypes.Client, target string, svc *types.NFSService) error {
	queryCtx, cancel := context.WithTimeout(ctx, time.Second*120)
	defer cancel()

	// Send this request to target.
	c = c.UseTarget(target)

	err := c.Query(queryCtx, "DELETE", types.ExtendedPathPrefix, &api.NewURL().Path("services", "nfs").URL, svc, nil)
	if err != nil {
		return fmt.Errorf("failed deleting NFS service: %w", err)
	}

	return nil
}

// Send a request to start certain service at the target node (hostname for remote target).
// RGW may need readiness waits for pending recovery, the requested activation,
// and a verified rollback (up to two minutes each, plus one minute of overhead).
func SendServicePlacementReq(ctx context.Context, c mcTypes.Client, data *types.EnableService, target string) error {
	timeout := 5 * time.Minute
	if data.Name == "rgw" {
		timeout = 7 * time.Minute
	}
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Send this request to target.
	c = c.UseTarget(target)

	err := c.Query(queryCtx, "PUT", types.ExtendedPathPrefix, &api.NewURL().Path("services", data.Name).URL, data, nil)
	if err != nil {
		return fmt.Errorf("failed placing service %s: %w", data.Name, err)
	}

	return nil
}

// CheckRGWPlacementSupport verifies the target understands explicit TLS intent.
func CheckRGWPlacementSupport(ctx context.Context, c mcTypes.Client, target string) error {
	return checkTargetCapability(ctx, c, target, "placement-rgw", "RGW placement")
}

// CheckRGWBindAddressSupport verifies the target understands an RGW bind
// address. An older member would ignore it and listen on every address.
func CheckRGWBindAddressSupport(ctx context.Context, c mcTypes.Client, target string) error {
	return checkTargetCapability(ctx, c, target, "rgw-bind-address", "RGW bind address")
}

// checkTargetCapability refuses a target that does not advertise capability,
// including one so old that it has no capabilities endpoint at all.
func checkTargetCapability(ctx context.Context, c mcTypes.Client, target, capability, feature string) error {
	queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var capabilities types.Capabilities
	err := c.UseTarget(target).Query(queryCtx, http.MethodGet, types.ExtendedPathPrefix, &api.NewURL().Path("cluster", "capabilities").URL, nil, &capabilities)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return fmt.Errorf("failed to query %s support for %s: %w", feature, target, err)
	}
	if !slices.Contains(capabilities.Supported, capability) {
		return api.StatusErrorf(http.StatusBadRequest, "%s capability is unavailable for member %s", capability, target)
	}
	return nil
}

// Sends a request to the host to restart the provided service.
func RestartService(ctx context.Context, c mcTypes.Client, data *types.Services) error {
	// 120 second timeout for waiting.
	queryCtx, cancel := context.WithTimeout(ctx, time.Second*120)
	defer cancel()

	err := c.Query(queryCtx, "POST", types.ExtendedPathPrefix, &api.NewURL().Path("services", "restart").URL, data, nil)
	if err != nil {
		url := c.URL()
		return fmt.Errorf("failed Forwarding To: %s: %w", url.String(), err)
	}

	return nil
}

// Sends the desired list of services to be restarted on every other member of the cluster.
func SendRestartRequestToClusterMembers(ctx context.Context, s mcTypes.State, services []string) error {
	// Populate the restart request data.
	var data types.Services
	for _, service := range services {
		data = append(data, types.Service{Service: service})
	}

	// Get a collection of clients to every other cluster member, with the notification user-agent set.
	cluster, err := s.Connect().Cluster(false)
	if err != nil {
		clilogger.Errorf("failed to get a client for every cluster member: %v", err)
		return err
	}

	for _, remoteClient := range cluster {
		// In order send restart to each cluster member and wait.
		err = RestartService(ctx, remoteClient, &data)
		if err != nil {
			clilogger.Errorf("restart error: %v", err)
			return err
		}
	}

	return nil
}

// DeleteSMBService requests confirmed group-aware retirement on one member.
func DeleteSMBService(ctx context.Context, c mcTypes.Client, target string, svc *types.SMBService) error {
	queryCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	c = c.UseTarget(target)
	return c.Query(queryCtx, "DELETE", types.ExtendedPathPrefix, &api.NewURL().Path("services", "smb").URL, svc, nil)
}

// GetSMBService returns the nonsecret native member diagnostic, including failed owners.
func GetSMBService(ctx context.Context, c mcTypes.Client, target string) (types.SMBStatus, error) {
	queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c = c.UseTarget(target)
	var status types.SMBStatus
	err := c.Query(queryCtx, "GET", types.ExtendedPathPrefix, &api.NewURL().Path("services", "smb").URL, nil, &status)
	return status, err
}
