package ceph

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/canonical/microceph/microceph/common"
	"github.com/canonical/microceph/microceph/constants"
	"github.com/canonical/microceph/microceph/dsl"
	"github.com/canonical/microceph/microceph/interfaces"

	"github.com/spf13/afero"
	"github.com/tidwall/gjson"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/revert"

	"github.com/canonical/lxd/shared"
	mcTypes "github.com/canonical/microcluster/v3/microcluster/types"
	"github.com/pborman/uuid"

	"github.com/canonical/microceph/microceph/api/types"
	"github.com/canonical/microceph/microceph/database"
	"github.com/canonical/microceph/microceph/logger"
)

// PathValidator provides an interface for validating device paths - introduced for mocking in tests.
type PathValidator interface {
	IsBlockdevPath(path string) bool
}

// SharedPathValidator is the production implementation using shared.IsBlockdevPath.
type SharedPathValidator struct{}

// IsBlockdevPath validates if the given path is a block device path.
func (v SharedPathValidator) IsBlockdevPath(path string) bool {
	return shared.IsBlockdevPath(path)
}

// MountChecker provides an interface for checking if devices are mounted - introduced for mocking in tests.
type MountChecker interface {
	IsMounted(device string) (bool, error)
}

// SharedMountChecker is the production implementation using common.IsMounted.
type SharedMountChecker struct{}

// IsMounted checks if the given device is mounted.
func (m SharedMountChecker) IsMounted(device string) (bool, error) {
	return common.IsMounted(device)
}

// CephDeviceChecker provides an interface for checking whether a device is already used by Ceph.
type CephDeviceChecker interface {
	IsCephDevice(device string) (bool, error)
}

// SharedCephDeviceChecker is the production implementation using common.IsCephDevice.
type SharedCephDeviceChecker struct{}

// IsCephDevice checks if the given device is used by Ceph.
func (c SharedCephDeviceChecker) IsCephDevice(device string) (bool, error) {
	return common.IsCephDevice(device)
}

// FileStater provides an interface for getting file statistics - introduced for mocking in tests.
type FileStater interface {
	GetFileStat(path string) (uid int, gid int, major uint32, minor uint32, inode uint64, nlink int, err error)
}

// SharedFileStater is the production implementation using shared.GetFileStat.
type SharedFileStater struct{}

// GetFileStat gets file statistics for the given path.
func (f SharedFileStater) GetFileStat(path string) (uid int, gid int, major uint32, minor uint32, inode uint64, nlink int, err error) {
	return shared.GetFileStat(path)
}

// PristineChecker provides an interface for checking if a block device is pristine - introduced for mocking in tests.
type PristineChecker interface {
	IsPristineDisk(devicePath string) (bool, error)
}

// SharedPristineChecker is the production implementation for checking pristine disks.
type SharedPristineChecker struct{}

// IsPristineDisk checks if a block device is pristine by delegating to the common storage module.
func (p SharedPristineChecker) IsPristineDisk(devicePath string) (bool, error) {
	return common.IsPristineDisk(devicePath)
}

// OSDManager handles OSD operations. It holds the state, a runner for executing commands and a filesystem interface.
type OSDManager struct {
	state             mcTypes.State
	runner            common.Runner
	fs                afero.Fs
	lockCarrierFunc   func(string, func(string) error) error
	storage           interfaces.StorageInterface
	validator         PathValidator
	mountChecker      MountChecker
	cephDeviceChecker CephDeviceChecker
	fileStater        FileStater
	pristineChecker   PristineChecker
}

// NewOSDManager returns a new OSD manager instance.
func NewOSDManager(s mcTypes.State) *OSDManager {
	return &OSDManager{
		state:             s,
		runner:            common.ProcessExec,
		fs:                afero.NewOsFs(),
		lockCarrierFunc:   withExclusiveCarrierLock,
		storage:           StorageImpl{},
		validator:         SharedPathValidator{},
		mountChecker:      SharedMountChecker{},
		cephDeviceChecker: SharedCephDeviceChecker{},
		fileStater:        SharedFileStater{},
		pristineChecker:   SharedPristineChecker{},
	}
}

func (m *OSDManager) prepareDisk(disk *types.DiskParameter, suffix string, osdPath string, osdID int64) error {
	// Check if device is mounted (only for actual block devices, not loop files)
	if m.validator.IsBlockdevPath(disk.Path) {
		mounted, err := m.mountChecker.IsMounted(disk.Path)
		if err != nil {
			return fmt.Errorf("failed to check if device %s is mounted: %w", disk.Path, err)
		}
		if mounted {
			return fmt.Errorf("device %s is currently mounted and cannot be used - aborting", disk.Path)
		}
	}

	if disk.Wipe {
		err := m.timeoutWipe(disk.Path)
		if err != nil {
			return fmt.Errorf("failed to wipe device %s: %w", disk.Path, err)
		}
	}
	if disk.Encrypt {
		err := m.CheckEncryptSupport()
		if err != nil {
			return fmt.Errorf("encryption unsupported on this machine: %w", err)
		}
		path, err := m.setupEncryptedOSD(disk.Path, osdPath, osdID, suffix)
		if err != nil {
			return fmt.Errorf("failed to encrypt device %s: %w", disk.Path, err)
		}
		disk.Path = path
	}
	// Only the data device needs to be symlinked (suffix != "").
	// Other devices (WAL and DB) are automatically handled by Ceph itself.
	if suffix != "" {
		return nil
	}
	link := filepath.Join(osdPath, "block")
	lfs, ok := m.fs.(afero.Linker)
	if !ok {
		return fmt.Errorf("%T doesn't support symlinks", m.fs)
	}
	err := lfs.SymlinkIfPossible(disk.Path, link)
	if err != nil {
		logger.Errorf("failed to symlink %s: %v", disk.Path, err)
		return err
	}
	return nil
}

// setupEncryptedOSD sets up an encrypted OSD on the given disk.
//
// Takes a path to the disk device as well as the OSD data path, the OSD id and
// a suffix (to differentiate invocations between data, WAL and DB devices).
// Returns the path to the encrypted device and an error if any.
func (m *OSDManager) setupEncryptedOSD(devicePath string, osdDataPath string, osdID int64, suffix string) (string, error) {
	lfs, ok := m.fs.(afero.Linker)
	if !ok {
		return "", fmt.Errorf("symlinks not supported by this filesystem")
	}
	err := lfs.SymlinkIfPossible(devicePath, filepath.Join(osdDataPath, "unencrypted"+suffix))
	if err != nil {
		logger.Errorf("failed to symlink unencrypted block device %s: %v", devicePath, err)
		return "", fmt.Errorf("failed to add unencrypted block symlink: %w", err)
	}

	// Create a key for the encrypted device
	key, err := createKey()
	if err != nil {
		return "", fmt.Errorf("key creation error: %w", err)
	}

	// Store key in ceph key value store
	err = m.storeKey(key, osdID, suffix)
	if err != nil {
		return "", fmt.Errorf("key store error: %w", err)
	}

	// Encrypt the device
	err = encryptDevice(devicePath, key)
	if err != nil {
		return "", fmt.Errorf("failed to encrypt: %w", err)
	}

	// Open the encrypted device
	encryptedDevicePath, err := openEncryptedDevice(devicePath, osdID, key, suffix)
	if err != nil {
		return "", fmt.Errorf("failed to open: %w", err)
	}
	return encryptedDevicePath, nil
}

// createKey creates a 128 bytes long key for use with LUKS.
func createKey() ([]byte, error) {
	// Generate a random data.
	key := make([]byte, 96)
	_, err := rand.Read(key)
	if err != nil {
		return nil, fmt.Errorf("failed to generate random key: %w", err)
	}

	// Encode as base64, this results in 128 bytes.
	return []byte(base64.StdEncoding.EncodeToString(key)), nil
}

// encryptDevice encrypts the given device with the given key.
func encryptDevice(path string, key []byte) error {
	// Run the cryptsetup command.
	cmd := exec.Command(
		"cryptsetup",
		"--batch-mode",
		"--key-file", "-",
		"luksFormat",
		path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("error in cryptsetup pipe: %s", err)
	}
	_, err = stdin.Write(key)
	if err != nil {
		return fmt.Errorf("error writing key to cryptsetup pipe: %s", err)
	}
	stdin.Close()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to luksFormat device: %s, %s, %s", path, err, out)
	}
	return nil
}

// Store the key in the ceph key value store, under a name that derives from the osd id.
func (m *OSDManager) storeKey(key []byte, osdID int64, suffix string) error {
	// Run the ceph config-key set command
	_, err := m.runner.RunCommand("ceph", "config-key", "set", fmt.Sprintf("microceph:osd%s.%d/key", suffix, osdID), string(key))
	if err != nil {
		return fmt.Errorf("failed to store key: %w", err)
	}
	return nil
}

// Open the encrypted device and return its path.
func openEncryptedDevice(path string, osdID int64, key []byte, suffix string) (string, error) {
	// Run the cryptsetup open command, expect key on stdin
	cmd := exec.Command(
		"cryptsetup",
		"--keyfile-size", "128",
		"--key-file", "-",
		"luksOpen",
		path,
		fmt.Sprintf("luksosd%s-%d", suffix, osdID),
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", fmt.Errorf("error in cryptsetup pipe: %s", err)
	}
	_, err = stdin.Write(key)
	if err != nil {
		return "", fmt.Errorf("error writing key to cryptsetup pipe: %s", err)
	}
	stdin.Close()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(`failed to luksOpen: %s, %s, %s

NOTE: OSD Encryption requires a snapd >= 2.59.1
Verify your version of snapd by running "snap version"
`, path, err, out)
	}
	return fmt.Sprintf("/dev/mapper/luksosd%s-%d", suffix, osdID), nil
}

// CheckEncryptSupport checks if the kernel supports encryption.
// Checks performed:
// - Check if the kernel module is loaded.
// - Check if we have a mapper control file.
// - Check if we can access /run
func (m *OSDManager) CheckEncryptSupport() error {
	// Check if we have a mapper
	_, err := m.fs.Stat("/dev/mapper/control")
	if err != nil {
		return fmt.Errorf("missing /dev/mapper/control: %w", err)
	}

	// Check if the dm-crypt interface is not connected.
	if !isIntfConnected("dm-crypt") {
		helper := "use \"sudo snap connect microceph:dm-crypt ; sudo snap restart microceph.daemon\" to enable encryption."
		return fmt.Errorf("dm-crypt interface connection missing: \n%s", helper)
	}

	// Check if we have the dm_crypt module
	inf, err := m.fs.Stat("/sys/module/dm_crypt")
	if err != nil || inf == nil || !inf.IsDir() {
		return fmt.Errorf("missing dm_crypt module: %w", err)
	}

	// Check if we can list the /run directory; older snapd had an issue with this, https://github.com/snapcore/snapd/pull/12445
	_, err = afero.ReadDir(m.fs, "/run")
	if err != nil {
		return fmt.Errorf("can't access /run, might need to update snapd to >=2.59.1: %w", err)
	}
	return nil
}

// switchFailureDomain switches the default crush rule and any pools on the
// old failure domain's auto rule to the new domain's auto rule, creating the
// target rule first if it is missing (adopted clusters may not have it).
//
// The writes are guarded against stale holders of the failure domain
// transition lock: a transition whose lease expired mid-run loses mutual
// exclusion without noticing, and its remaining writes must not revert a
// transition the lock reclaimer completed in the meantime. The default rule
// is therefore only updated if it is still on the source rule or already on
// the target rule (a custom default rule is overridden, as before), and each
// pool is only migrated if it is still on the source rule. Skipped writes are
// re-converged by the next transition run.
func (m *OSDManager) switchFailureDomain(old string, new string) error {
	var err error

	oldRule := fmt.Sprintf("microceph_auto_%s", old)
	newRule := fmt.Sprintf("microceph_auto_%s", new)
	// Adopted clusters may not yet have the microceph auto rules, so we need
	// to create the target rules so the switch doesn't fail on rule lookup.
	if !haveCrushRule(newRule) {
		logger.Debugf("Adding missing crush rule %v", newRule)
		err = addCrushRule(newRule, new)
		if err != nil {
			return fmt.Errorf("failed to add crush rule %s: %w", newRule, err)
		}
	}

	currentDefault, err := getDefaultCrushRule()
	if err != nil {
		return fmt.Errorf("failed to get default crush rule: %w", err)
	}
	currentDefaultName, err := getCrushRuleName(currentDefault)
	if err != nil {
		return fmt.Errorf("failed to resolve default crush rule name: %w", err)
	}
	if isAutoCrushRule(currentDefaultName) && currentDefaultName != oldRule && currentDefaultName != newRule {
		// The cluster moved to another auto failure domain since this
		// transition decided to run: its lock lease expired mid-transition
		// and the reclaimer completed its own transition. Don't revert it.
		logger.Warnf("Not setting default crush rule to %s: the default moved to %s in the meantime", newRule, currentDefaultName)
	} else {
		logger.Debugf("Setting default crush rule to %v", newRule)
		err = setDefaultCrushRule(newRule)
		if err != nil {
			return err
		}
	}

	osdPools, err := getPoolsForDomain(old)
	logger.Debugf("Found pools %v for domain %v", osdPools, old)
	if err != nil {
		return err
	}
	for _, pool := range osdPools {
		// The pool list may be stale for the same reason as the default rule
		// above, and an operator may have moved the pool to a custom rule in
		// the meantime: only migrate pools still on the source rule.
		poolRule, err := getPoolCrushRule(pool)
		if err != nil {
			return fmt.Errorf("failed to get current crush rule of pool %s: %w", pool, err)
		}
		if poolRule != oldRule {
			logger.Warnf("Not moving pool %s to crush rule %s: the pool is now on %s", pool, newRule, poolRule)
			continue
		}
		logger.Debugf("Setting pool %v crush rule to %v", pool, newRule)
		err = setPoolCrushRule(pool, newRule)
		if err != nil {
			return err
		}
	}
	return nil
}

// azData holds availability zone information for a host.
// uniqueAZs facilitates getting a count of unique AZs, and not just number of hosts using an AZ
type azData struct {
	hostAZ    string
	uniqueAZs map[string]bool
}

// getAZData retrieves the AZ for the given hostname and all unique AZs from
// the host_tags table. Returns empty azData if no AZ is configured for the host.
// Handles its own DB transaction. Package-level function var for testability.
var getAZData = func(ctx context.Context, s mcTypes.State, hostname string) (azData, error) {
	var data azData

	err := s.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		azKey := "availability-zone"
		tags, err := getHostTags(ctx, tx, database.HostTagFilter{Key: &azKey})
		if err != nil {
			return fmt.Errorf("failed to get host tags: %w", err)
		}

		data.uniqueAZs = make(map[string]bool)
		for _, tag := range tags {
			data.uniqueAZs[tag.Value] = true
			if tag.Member == hostname {
				data.hostAZ = tag.Value
			}
		}
		return nil
	})

	return data, err
}

// updateTopology sets up CRUSH rack topology when availability zones are configured.
// Each AZ becomes a rack bucket, and hosts are moved under their AZ rack. When there
// are 3 or more unique AZs, the failure domain is switched to rack.
func (m *OSDManager) updateTopology(ctx context.Context) error {
	hostname := m.state.Name()

	data, err := getAZData(ctx, m.state, hostname)
	if err != nil {
		return err
	}

	// No AZ for this host — non-AZ cluster.
	if data.hostAZ == "" {
		return nil
	}

	logger.Infof("Setting up CRUSH topology for host %s in AZ %s", hostname, data.hostAZ)

	// Create the AZ rack bucket and move it under root default.
	// Prefix AZ names with "az." to avoid collisions with existing CRUSH bucket names.
	// Doesn't fail on existing, can repeat safely if failure
	rackBucket := fmt.Sprintf("az.%s", data.hostAZ)
	_, err = cephRunContext(ctx, "osd", "crush", "add-bucket", rackBucket, "rack")
	if err != nil {
		return fmt.Errorf("failed to create rack bucket %s: %w", rackBucket, err)
	}
	_, err = cephRunContext(ctx, "osd", "crush", "move", rackBucket, "root=default")
	if err != nil {
		return fmt.Errorf("failed to move rack %s under root: %w", rackBucket, err)
	}

	// Create the host bucket explicitly before moving it under the AZ rack.
	// Although Ceph creates host buckets when an OSD is added, there is a race
	// between OSD registration and this topology update — the host bucket may
	// not yet exist in the CRUSH map, causing "crush move" to fail with ENOENT.
	_, err = cephRunContext(ctx, "osd", "crush", "add-bucket", hostname, "host")
	if err != nil {
		return fmt.Errorf("failed to create host bucket %s: %w", hostname, err)
	}
	_, err = cephRunContext(ctx, "osd", "crush", "move", hostname, fmt.Sprintf("rack=%s", rackBucket))
	if err != nil {
		return fmt.Errorf("failed to move host %s under rack %s: %w", hostname, rackBucket, err)
	}

	// If we have 3+ unique AZs, consider switching failure domain to rack.
	if len(data.uniqueAZs) >= 3 {
		return m.promoteToRackFailureDomain(ctx, data)
	}

	return nil
}

// promoteToRackFailureDomain switches the cluster to rack failure domain once
// 3 or more availability zones have OSDs. The active-AZ count (the decision)
// and the crush rule updates run under the cluster-wide failure domain
// transition lock, so a concurrent host transition on another member cannot
// interleave and revert the promotion, and vice versa.
func (m *OSDManager) promoteToRackFailureDomain(ctx context.Context, data azData) error {
	err := serializedFailureDomainTransition(ctx, m.state, func() error {
		return m.promoteToRackFailureDomainLocked(ctx, data)
	})
	if errors.Is(err, ErrFailureDomainTransitionBusy) {
		// The OSD itself is healthy, so a busy lock must not fail the disk
		// add — but the promotion must not silently wait for the next disk
		// add either: record a pending reconciliation that retries it from
		// the current topology.
		logger.Warnf("skipping rack failure domain promotion, another transition is in progress; a reconciliation is scheduled")
		m.scheduleFailureDomainReconcile()
		return nil
	}
	return err
}

// promoteToRackFailureDomainLocked is the critical section of
// promoteToRackFailureDomain; the caller must hold the transition lock.
func (m *OSDManager) promoteToRackFailureDomainLocked(ctx context.Context, data azData) error {
	nodes, err := getOSDTreeNodes(ctx)
	if err != nil {
		return fmt.Errorf("failed to count AZs with OSDs: %w", err)
	}
	activeAZs := countAZsWithOSDs(nodes, data.uniqueAZs, data.hostAZ)
	if activeAZs < 3 {
		logger.Infof("Have %d unique AZs but only %d with OSDs, skipping rack switch", len(data.uniqueAZs), activeAZs)
		return nil
	}
	logger.Infof("Have %d AZs with OSDs, switching failure domain to rack", activeAZs)
	if !haveCrushRule("microceph_auto_rack") {
		err = addCrushRule("microceph_auto_rack", "rack")
		if err != nil {
			return fmt.Errorf("failed to add rack crush rule: %w", err)
		}
	}
	err = m.switchFailureDomain("osd", "rack")
	if err != nil {
		return fmt.Errorf("failed to switch to rack failure domain: %w", err)
	}
	// Also switch any pools that were on host domain to rack.
	err = m.switchFailureDomain("host", "rack")
	if err != nil {
		return fmt.Errorf("failed to switch host pools to rack failure domain: %w", err)
	}
	return nil
}

// updateFailureDomain checks if we need to update the crush rules failure domain.
// Once we have at least 3 nodes with at least 1 OSD each, we set the failure domain to host.
// Currently this function only handles scale-up scenarios, i.e. adding a new node.
// For clusters that have rack-level failure domain, we leave them alone. AZ tagged
// clusters with fewer than three active zones intentionally fall through to the
// host switch here so that updateTopology keeps the failure domain at OSD level for
// them, which would otherwise leave such clusters stuck at osd level forever.
//
// The rack-level decision and the rule updates it may trigger run under the
// cluster-wide failure domain transition lock: they are separate cluster-visible
// steps, and an unsynchronized stale host transition can revert a rack promotion
// another member completes in between.
func (m *OSDManager) updateFailureDomain(ctx context.Context, s mcTypes.State) error {
	logger.Infof("Checking if we need to update failure domain for OSDs")

	err := serializedFailureDomainTransition(ctx, s, func() error {
		return m.updateFailureDomainLocked(ctx, s)
	})
	if errors.Is(err, ErrFailureDomainTransitionBusy) {
		// The OSD itself is healthy, so a busy lock must not fail the disk
		// add — but the transition must not silently wait for the next disk
		// add either: record a pending reconciliation that retries it from
		// the current topology.
		logger.Warnf("skipping failure domain update, another transition is in progress; a reconciliation is scheduled")
		m.scheduleFailureDomainReconcile()
		return nil
	}
	return err
}

// updateFailureDomainLocked is the critical section of updateFailureDomain;
// the caller must hold the transition lock.
func (m *OSDManager) updateFailureDomainLocked(ctx context.Context, s mcTypes.State) error {
	// Rack-level failure domain governs the cluster; don't override it.
	onRack, err := IsOnRackRule()
	if err != nil {
		return fmt.Errorf("failed to check for rack failure domain: %w", err)
	}
	if onRack {
		logger.Infof("Cluster is on rack failure domain, skipping default failure domain update")
		return nil
	}

	numNodes, err := database.MemberCounter.Count(ctx, s)
	if err != nil {
		return fmt.Errorf("failed to count members: %w", err)
	}

	if numNodes >= 3 {
		logger.Infof("We have %d nodes, switching failure domain to host", numNodes)
		err = m.switchFailureDomain("osd", "host")
		if err != nil {
			return fmt.Errorf("failed to set host failure domain: %w", err)
		}
		logger.Infof("Successfully switched failure domain to host")
	}
	return nil
}

func (m *OSDManager) setStablePath(storage *api.ResourcesStorage, param *types.DiskParameter) error {
	// Validate the path.
	if !m.validator.IsBlockdevPath(param.Path) {
		logger.Errorf("not a block device path: %s", param.Path)
		return fmt.Errorf("invalid disk path: %s", param.Path)
	}

	_, _, major, minor, _, _, err := m.fileStater.GetFileStat(param.Path)
	if err != nil {
		logger.Errorf("failed to get block device path %s: %v", param.Path, err)
		return fmt.Errorf("invalid disk path: %w", err)
	}

	dev := fmt.Sprintf("%d:%d", major, minor)

	for _, disk := range storage.Disks {
		// Check if full disk.
		if disk.Device == dev {
			candidate := fmt.Sprintf("/dev/disk/by-id/%s", disk.DeviceID)

			// check if candidate exists
			if exists, _ := afero.Exists(m.fs, candidate); exists {
				if isDir, _ := afero.IsDir(m.fs, candidate); !isDir {
					param.Path = candidate
				}
			} else {
				candidate = fmt.Sprintf("/dev/disk/by-path/%s", disk.DevicePath)
				if exists, _ := afero.Exists(m.fs, candidate); exists {
					if isDir, _ := afero.IsDir(m.fs, candidate); !isDir {
						param.Path = candidate
					}
				}
			}

			break
		}

		// Check if partition.
		for _, part := range disk.Partitions {
			if part.Device == dev {
				rawPartitionPath := fmt.Sprintf("/dev/%s", part.ID)
				if param.Path == rawPartitionPath {
					logger.Infof("Keeping raw partition path for %s", param.Path)
					return nil
				}

				candidate := fmt.Sprintf("/dev/disk/by-id/%s-part%d", disk.DeviceID, part.Partition)
				if exists, _ := afero.Exists(m.fs, candidate); exists {
					param.Path = candidate
				} else {
					candidate = fmt.Sprintf("/dev/disk/by-path/%s-part%d", disk.DevicePath, part.Partition)
					if exists, _ := afero.Exists(m.fs, candidate); exists {
						param.Path = candidate
					}
				}

				break
			}
		}
	}
	logger.Infof("Set stable path for to %s", param.Path)
	return nil
}

// checkDeviceHasPartitions checks if a block device has partitions using the LXD resource API.
// Returns true if the device has partitions, false otherwise.
func (m *OSDManager) checkDeviceHasPartitions(storage *api.ResourcesStorage, devicePath string) (bool, error) {
	// Only check block devices
	if !m.validator.IsBlockdevPath(devicePath) {
		return false, nil
	}

	_, _, major, minor, _, _, err := m.fileStater.GetFileStat(devicePath)
	if err != nil {
		return false, fmt.Errorf("failed to get device info for %s: %w", devicePath, err)
	}

	dev := fmt.Sprintf("%d:%d", major, minor)

	// Find the disk in storage info
	for _, disk := range storage.Disks {
		if disk.Device == dev {
			// Check if this disk has any partitions
			if len(disk.Partitions) > 0 {
				logger.Debugf("Device %s has %d partitions", devicePath, len(disk.Partitions))
				return true, nil
			}
			break
		}
	}

	return false, nil
}

// parseBackingSpec parses a loopback file specification.
// The specification is of the form "loop,<size><unit>,<number>".
// The function returns the size in MB and the number of disks.
func parseBackingSpec(spec string) (uint64, int, error) {
	r := regexp.MustCompile("loop,([1-9][0-9]*[MGT]),([1-9][0-9]*)")

	match := r.FindStringSubmatch(spec)
	if match == nil {
		return 0, 0, fmt.Errorf("illegal spec: %s", spec)
	}
	// Parse the size and unit from the first matched group.
	sizeStr := match[1][:len(match[1])-1]
	unit := match[1][len(match[1])-1:]

	size, err := strconv.ParseUint(sizeStr, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to parse size from spec %s: %w", spec, err)
	}

	// Convert the size to MB.
	switch strings.ToUpper(unit) {
	case "G":
		size *= 1024
	case "T":
		size *= 1024 * 1024
	}

	num, err := strconv.Atoi(match[2])
	if err != nil {
		return 0, 0, fmt.Errorf("failed to parse number disks from spec %s: %w", spec, err)
	}

	return size, num, nil
}

// getFreeSpace returns the number of free megabytes of disk capacity
// available at the given path.
func getFreeSpace(path string) (uint64, error) {
	var stat syscall.Statfs_t

	// Perform a system call to get file system statistics.
	err := syscall.Statfs(path, &stat)
	if err != nil {
		return 0, err
	}

	// Calculate free space in bytes and convert to megabytes.
	// stat.Bavail gives free blocks available to a non-superuser.
	// stat.Bsize gives the size of each block in bytes.
	freeSpace := stat.Bavail * uint64(stat.Bsize) / 1024 / 1024

	return freeSpace, nil
}

// createBackingFile creates a backing file of the given size in MB
// and returns the file name.
func (m *OSDManager) createBackingFile(dir string, size uint64) (string, error) {
	backing := filepath.Join(dir, "osd-backing.img")
	_, err := m.runner.RunCommand("truncate", "-s", fmt.Sprintf("%dM", size), backing)
	if err != nil {
		return "", fmt.Errorf("failed to create backing file %s: %w", backing, err)
	}
	return backing, nil
}

// addLoopBackOSDs adds OSDs to the cluster backed by loopback files
func (m *OSDManager) addLoopBackOSDs(ctx context.Context, spec string) error {
	size, num, err := parseBackingSpec(spec)
	if err != nil {
		return err
	}
	err = m.checkStorageEligibility(ctx)
	if err != nil {
		return err
	}

	// check available capacity for backing files under $SNAP_COMMON
	freeSpace, err := getFreeSpace(os.Getenv("SNAP_COMMON"))
	if err != nil {
		return err
	}
	if freeSpace < size*uint64(num) {
		return fmt.Errorf("insufficient free space for %d loopback files of size %dMB", num, size)
	}
	// create backing files in a loop and add them to the cluster
	for i := 0; i < num; i++ {
		err = m.doAddOSD(ctx, types.DiskParameter{LoopSize: size}, nil, nil)
		if err != nil {
			return fmt.Errorf("failed to add loop OSD: %w", err)
		}
	}
	return nil
}

// checkPartitionsOnDevice checks if a device has partitions and returns an error if it does (unless wipe is enabled)
func (m *OSDManager) checkPartitionsOnDevice(disk *types.DiskParameter, storage *api.ResourcesStorage, deviceType string) error {
	if !disk.Wipe {
		hasPartitions, err := m.checkDeviceHasPartitions(storage, disk.Path)
		if err != nil {
			return fmt.Errorf("failed to check partitions on %s device %s: %w", deviceType, disk.Path, err)
		}
		if hasPartitions {
			return fmt.Errorf("%s device %s has partitions - use --wipe to override", deviceType, disk.Path)
		}
	}
	return nil
}

// checkPristineDevice checks if a device is pristine and returns an error if it's not (unless wipe is enabled)
func (m *OSDManager) checkPristineDevice(disk *types.DiskParameter, deviceType string) error {
	if disk.SkipPristineCheck {
		return nil
	}
	if !disk.Wipe {
		isPristine, err := m.pristineChecker.IsPristineDisk(disk.Path)
		if err != nil {
			return fmt.Errorf("failed to check if %s device %s is pristine: %w", deviceType, disk.Path, err)
		}
		if !isPristine {
			return fmt.Errorf("%s device %s is not pristine (contains data) - use --wipe to override", deviceType, disk.Path)
		}
	}
	return nil
}

// bootstrapOSD bootstraps an OSD.
func (m *OSDManager) bootstrapOSD(osdDataPath string, nr int64, wal, db *types.DiskParameter, storage *api.ResourcesStorage) error {
	logger.Infof("Bootstrapping OSD %s to %d", osdDataPath, nr)
	var err error

	args := []string{"--mkfs", "--no-mon-config", "-i", fmt.Sprintf("%d", nr)}
	if wal != nil {
		err = m.setStablePath(storage, wal)
		if err != nil {
			return fmt.Errorf("failed to set stable path for WAL: %w", err)
		}

		// Check for partitions on WAL device unless wipe is enabled
		err = m.checkPartitionsOnDevice(wal, storage, "WAL")
		if err != nil {
			return err
		}

		// Check if WAL device is pristine unless wipe is enabled
		err = m.checkPristineDevice(wal, "WAL")
		if err != nil {
			return err
		}

		err = m.prepareDisk(wal, ".wal", osdDataPath, nr)
		if err != nil {
			return fmt.Errorf("failed to set up WAL device: %w", err)
		}
		args = append(args, []string{"--bluestore-block-wal-path", wal.Path}...)
	}
	if db != nil {
		err = m.setStablePath(storage, db)
		if err != nil {
			return fmt.Errorf("failed to set stable path for DB: %w", err)
		}

		// Check for partitions on DB device unless wipe is enabled
		err = m.checkPartitionsOnDevice(db, storage, "DB")
		if err != nil {
			return err
		}

		// Check if DB device is pristine unless wipe is enabled
		err = m.checkPristineDevice(db, "DB")
		if err != nil {
			return err
		}

		err = m.prepareDisk(db, ".db", osdDataPath, nr)
		if err != nil {
			return fmt.Errorf("failed to set up DB device: %w", err)
		}
		args = append(args, []string{"--bluestore-block-db-path", db.Path}...)
	}

	_, err = m.runner.RunCommand("ceph-osd", args...)
	if err != nil {
		return fmt.Errorf("failed to bootstrap OSD: %w", err)
	}

	logger.Infof("OSD %s bootstrapped successfully", osdDataPath)
	return nil
}

func validateBulkDiskAdditionArgs(disks []types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) error {
	// No validation for non-batch requests.
	if len(disks) == 1 {
		return nil
	}

	// check if wal/db devices are provided for batch request.
	if wal != nil || db != nil {
		err := fmt.Errorf("wal/db devices are not supported in batch disk addition")
		logger.Error(err.Error())
		return err
	}

	// check if loop spec is provided in batch request arguments.
	for _, disk := range disks {
		if strings.HasPrefix(disk.Path, constants.LoopSpecId) {
			err := fmt.Errorf("cannot add loop spec '%s', add a single loop spec or one or more block device paths", disk.Path)
			logger.Error(err.Error())
			return err
		}
	}

	return nil
}

// prepareValidationFailureResp generates the failure response for argument validation errors.
func prepareValidationFailureResp(disks []types.DiskParameter, err error) types.DiskAddResponse {
	ret := types.DiskAddResponse{ValidationError: err.Error()}

	for _, disk := range disks {
		// Only append this error for the first disk since
		ret.Reports = append(ret.Reports, types.DiskAddReport{Path: disk.Path, Report: "Failure", Error: ""})
	}

	return ret
}

// checkStorageEligibility verifies that the local member is allowed to enroll
// OSDs under the active declarative placement policy (CE142).
//
// Storage is the one fail-closed dimension of the policy. With no active policy
// storage is unmanaged and enrollment proceeds, but once a policy is active the
// stored snapshot is the authoritative allow-list: enrollment requires this
// member to be present in it with an explicit storage_eligible:true. A member
// that is absent from the snapshot, or present with the field omitted, is
// denied -- because PUT replaces the whole policy, a grant made by an earlier
// policy is not inherited by the one that supersedes it. Only new enrollment is
// gated; existing OSDs are untouched.
func (m *OSDManager) checkStorageEligibility(ctx context.Context) error {
	if m.state == nil {
		return nil
	}

	var active bool
	var policyJSON string
	err := m.state.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rec, err := database.GetPlacementPolicy(ctx, tx)
		if err != nil {
			return err
		}
		active = rec.Active
		policyJSON = rec.PolicyJSON
		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to retrieve placement policy: %w", err)
	}
	if !active {
		return nil
	}
	if policyJSON == "" {
		return fmt.Errorf("role-management is enabled but no placement policy is installed")
	}

	var policy types.PlacementPolicy
	err = json.Unmarshal([]byte(policyJSON), &policy)
	if err != nil {
		return fmt.Errorf("failed to unmarshal placement policy: %w", err)
	}

	localName := m.state.Name()
	memberPolicy, ok := policy.Members[localName]
	if !ok {
		return fmt.Errorf("Cannot enroll OSD: member %q is not present in the active policy", localName)
	}
	if memberPolicy.StorageEligible == nil || !*memberPolicy.StorageEligible {
		return fmt.Errorf("Cannot enroll OSD: member %q does not have the 'storage' role assigned", localName)
	}

	return nil
}

// addBulkDisks adds multiple disks as OSDs and generates the API response for request.
func (m *OSDManager) addBulkDisks(ctx context.Context, disks []types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) types.DiskAddResponse {
	ret := types.DiskAddResponse{}

	err := m.checkStorageEligibility(ctx)
	if err != nil {
		return prepareValidationFailureResp(disks, err)
	}

	if len(disks) == 1 {
		// Validate
		err := m.validateAddOSDArgs(disks[0], wal, db)
		if err != nil {
			return prepareValidationFailureResp(disks, err)
		}
		// Add single disk with requested WAL/DB devices.
		resp := m.addSingleDisk(ctx, disks[0], wal, db)
		ret.Reports = append(ret.Reports, resp)
		ret.ValidationError = "" // Validation is done for batch requests.
		return ret
	}

	// validate Arguments for batch request.
	err = validateBulkDiskAdditionArgs(disks, wal, db)
	if err != nil {
		// Disk addition is skipped if validation errors are found.
		return prepareValidationFailureResp(disks, err)
	} else {
		ret.ValidationError = ""
	}

	// Add all requested disks.
	for _, disk := range disks {
		resp := m.addSingleDisk(ctx, disk, nil, nil)
		ret.Reports = append(ret.Reports, resp)
	}

	return ret
}

// addSingleDisk is a wrapper around AddOSD which logs disk addition failures and returns a formatted response.
func (m *OSDManager) addSingleDisk(ctx context.Context, disk types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) types.DiskAddReport {
	if isLoopDevice(disk) {
		// Add file based OSDs.
		err := m.addLoopBackOSDs(ctx, disk.Path)
		if err != nil {
			logger.Errorf("failed to add disk: spec %s, err %v", disk.Path, err)
			return types.DiskAddReport{Path: disk.Path, Report: "Failure", Error: err.Error()}
		}
	} else {
		// Add physical disk based OSD.
		err := m.checkStorageEligibility(ctx)
		if err != nil {
			return types.DiskAddReport{Path: disk.Path, Report: "Failure", Error: err.Error()}
		}

		err = m.doAddOSD(ctx, disk, wal, db)
		if err != nil {
			logger.Errorf("failed to add disk: path %s, err %v", disk.Path, err)
			// return failure as response.
			return types.DiskAddReport{Path: disk.Path, Report: "Failure", Error: err.Error()}
		}
	}

	// return success as response.
	return types.DiskAddReport{Path: disk.Path, Report: "Success", Error: ""}
}

// addOSD adds an OSD to the cluster, given the data, WAL and DB devices and their respective
// flags for wiping and encrypting.
func (m *OSDManager) addOSD(ctx context.Context, data types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) error {
	logger.Infof("addOSD, params: %s, WAL: %v, DB: %v", data.Path, wal, db)

	err := m.checkStorageEligibility(ctx)
	if err != nil {
		return err
	}

	err = m.validateAddOSDArgs(data, wal, db)
	if err != nil {
		return err
	}

	return m.doAddOSD(ctx, data, wal, db)
}

// isLoopDevice checks whether a disk parameter refers to a loop device,
// either via the LoopSize field or a loop spec path.
func isLoopDevice(disk types.DiskParameter) bool {
	return disk.LoopSize != 0 || strings.HasPrefix(disk.Path, constants.LoopSpecId)
}

func (m *OSDManager) validateAddOSDArgs(data types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) error {
	if isLoopDevice(data) {
		if wal != nil || db != nil {
			return fmt.Errorf("loopback and WAL/DB are mutually exclusive")
		}
		if data.Encrypt {
			return fmt.Errorf("encryption is not supported on loop devices")
		}
	}
	return nil
}

// getStorageWithRetry calls GetStorage() up to 3 times, retrying on any error.
// It delegates to the shared GetStorageWithRetry helper so the daemon /resources
// endpoint and the OSD add/remove paths share identical retry behaviour.
func (m *OSDManager) getStorageWithRetry() (*api.ResourcesStorage, error) {
	return GetStorageWithRetry(m.storage.GetStorage)
}

func (m *OSDManager) stabilizeDevicePath(data *types.DiskParameter) (*api.ResourcesStorage, error) {
	logger.Infof("Stabilizing device path for %s", data.Path)
	if data.LoopSize != 0 {
		return nil, nil
	}

	storage, err := m.getStorageWithRetry()
	if err != nil {
		logger.Errorf("failed to stabilize device path for %s, err %v", data.Path, err)
		return nil, fmt.Errorf("unable to list system disks: %w", err)
	}
	err = m.setStablePath(storage, data)
	if err != nil {
		logger.Errorf("failed to set stable path for %s, err %v", data.Path, err)
		return nil, fmt.Errorf("failed to set stable disk path: %w", err)
	}
	logger.Infof("Stabilized device path for %s", data.Path)
	return storage, nil
}

func (m *OSDManager) createDiskRecord(ctx context.Context, data *types.DiskParameter) (int64, error) {
	var nr int64
	err := m.state.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		nr, err = database.CreateDisk(ctx, tx, database.Disk{Member: m.state.Name(), Path: data.Path})
		if err != nil {
			return fmt.Errorf("failed to record disk: %w", err)
		}
		return nil
	})
	if err != nil {
		return -1, err
	}

	logger.Infof("Created disk record for osd.%d", nr)
	return nr, nil
}

const (
	osdReadyMarkerFile           = "ready"
	osdReadyMarkerSuppressedFile = "ready.removing"
)

func getOSDDataPath(nr int64) string {
	return filepath.Join(constants.GetPathConst().DataPath, "osd", fmt.Sprintf("ceph-%d", nr))
}

func osdReadyMarkerPath(osdDataPath string) string {
	return filepath.Join(osdDataPath, osdReadyMarkerFile)
}

func osdSuppressedReadyMarkerPath(osdDataPath string) string {
	return filepath.Join(osdDataPath, osdReadyMarkerSuppressedFile)
}

func (m *OSDManager) suppressOSDAutostart(osd int64) (func() error, bool, error) {
	osdDataPath := getOSDDataPath(osd)
	readyPath := osdReadyMarkerPath(osdDataPath)
	suppressedPath := osdSuppressedReadyMarkerPath(osdDataPath)

	_, err := m.fs.Stat(readyPath)
	if err != nil {
		if os.IsNotExist(err) {
			_, suppressedErr := m.fs.Stat(suppressedPath)
			if suppressedErr == nil {
				logger.Infof("osd.%d autostart marker is already suppressed at %s", osd, suppressedPath)
				return func() error { return m.restoreOSDAutostart(osd) }, true, nil
			}
			if !os.IsNotExist(suppressedErr) {
				return nil, false, fmt.Errorf("failed to inspect suppressed autostart marker for osd.%d: %w", osd, suppressedErr)
			}
			return func() error { return nil }, false, nil
		}
		return nil, false, fmt.Errorf("failed to inspect autostart marker for osd.%d: %w", osd, err)
	}

	_, err = m.fs.Stat(suppressedPath)
	if err == nil {
		removeErr := m.fs.Remove(suppressedPath)
		if removeErr != nil {
			return nil, false, fmt.Errorf("failed to clear stale suppressed autostart marker for osd.%d: %w", osd, removeErr)
		}
	} else if !os.IsNotExist(err) {
		return nil, false, fmt.Errorf("failed to inspect stale suppressed autostart marker for osd.%d: %w", osd, err)
	}

	err = m.fs.Rename(readyPath, suppressedPath)
	if err != nil {
		return nil, false, fmt.Errorf("failed to suppress autostart marker for osd.%d: %w", osd, err)
	}

	logger.Infof("Temporarily suppressed autostart for osd.%d by renaming %s to %s", osd, readyPath, suppressedPath)
	return func() error { return m.restoreOSDAutostart(osd) }, true, nil
}

func (m *OSDManager) restoreOSDAutostart(osd int64) error {
	osdDataPath := getOSDDataPath(osd)
	readyPath := osdReadyMarkerPath(osdDataPath)
	suppressedPath := osdSuppressedReadyMarkerPath(osdDataPath)

	_, err := m.fs.Stat(suppressedPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to inspect suppressed autostart marker for osd.%d: %w", osd, err)
	}

	_, err = m.fs.Stat(readyPath)
	if err == nil {
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("failed to inspect autostart marker for osd.%d: %w", osd, err)
	}

	err = m.fs.Rename(suppressedPath, readyPath)
	if err != nil {
		return fmt.Errorf("failed to restore autostart marker for osd.%d: %w", osd, err)
	}

	logger.Infof("Restored autostart for osd.%d by renaming %s to %s", osd, suppressedPath, readyPath)
	return nil
}

func (m *OSDManager) setupRevert(ctx context.Context, data *types.DiskParameter, osdDataPath string) *revert.Reverter {
	revt := revert.New()
	revt.Add(func() {
		// try to cleanup, but don't fail
		_ = m.fs.RemoveAll(osdDataPath)
		_ = m.state.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			_ = database.DeleteDisk(ctx, tx, m.state.Name(), data.Path)
			return nil
		})
	})
	return revt
}

func (m *OSDManager) prepareOSDData(ctx context.Context, data *types.DiskParameter, osdDataPath string, nr int64) error {
	err := m.fs.MkdirAll(osdDataPath, 0700)
	if err != nil {
		logger.Errorf("failed to create dir %s, err %v", osdDataPath, err)
		return fmt.Errorf("failed to create OSD directory: %w", err)
	}

	if data.LoopSize != 0 {
		backing, err := m.createBackingFile(osdDataPath, data.LoopSize)
		if err != nil {
			return err
		}
		data.Path = backing
		// update db, it didn't have a path before
		err = m.state.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			err = database.OSDQuery.UpdatePath(ctx, m.state, nr, backing)
			if err != nil {
				return fmt.Errorf("failed to update disk record: %w", err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func (m *OSDManager) generateOSDFiles(osdDataPath string, nr int64) error {
	err := genAuth(filepath.Join(osdDataPath, "keyring"), fmt.Sprintf("osd.%d", nr), []string{"mgr", "allow profile osd"}, []string{"mon", "allow profile osd"}, []string{"osd", "allow *"})
	if err != nil {
		logger.Errorf("failed to generate OSD files, osd path %s, err %v", osdDataPath, err)
		return fmt.Errorf("failed to generate OSD keyring: %w", err)
	}

	fsid := uuid.NewRandom().String()
	err = afero.WriteFile(m.fs, filepath.Join(osdDataPath, "fsid"), []byte(fsid), 0600)
	if err != nil {
		logger.Errorf("failed to write fsid, osd path %s, err %v", osdDataPath, err)
		return fmt.Errorf("failed to write fsid: %w", err)
	}
	logger.Infof("Generated OSD files for osd.%d, fsid %s", nr, fsid)
	return nil
}

// registerOSD creates the OSD id in the osdmap before first start. ceph-osd's
// boot-time "osd crush set-device-class" is a silent no-op for ids absent from
// the osdmap, so without this a new OSD comes up with no device class.
func (m *OSDManager) registerOSD(osdDataPath string, nr int64) error {
	fsid, err := afero.ReadFile(m.fs, filepath.Join(osdDataPath, "fsid"))
	if err != nil {
		return fmt.Errorf("failed to read OSD fsid: %w", err)
	}

	_, err = m.runner.RunCommand("ceph", "osd", "new", strings.TrimSpace(string(fsid)), fmt.Sprintf("%d", nr))
	if err != nil {
		return fmt.Errorf("failed to register osd.%d in osdmap: %w", nr, err)
	}

	logger.Infof("Registered osd.%d in osdmap", nr)
	return nil
}

func (m *OSDManager) spawnOSD(nr int64) error {
	logger.Infof("Spawning OSD %d", nr)
	err := snapRestart("osd", true)
	if err == nil {
		return nil
	}

	logger.Warnf("Initial OSD service restart failed for osd.%d, retrying after cooldown: %v", nr, err)
	time.Sleep(15 * time.Second)

	err = snapStart("osd", true)
	if err != nil {
		return fmt.Errorf("failed to start osd.%d: %w", nr, err)
	}
	return nil
}

func (m *OSDManager) doAddOSDWithStorage(ctx context.Context, data types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter, storage *api.ResourcesStorage, generatedAux *generatedAuxDevicesManifest) (retErr error) {
	var err error
	nr := int64(-1)
	defer func() {
		if retErr == nil || generatedAux == nil {
			return
		}

		// nr == -1 means no OSD record exists yet. Keep it negative so cleanup
		// removes our generated partitions without closing OSD 0's WAL/DB mappers.
		cleanupErr := m.cleanupGeneratedAuxEntries(ctx, generatedAux, nr)
		if cleanupErr != nil {
			logger.Errorf("failed to clean generated WAL/DB partitions after add failure: %v", cleanupErr)
			retErr = fmt.Errorf("%w (automatic cleanup of generated WAL/DB partitions also failed: %v)", retErr, cleanupErr)
		}
	}()

	if storage == nil {
		storage, err = m.stabilizeDevicePath(&data)
		if err != nil {
			logger.Errorf("failed to stabilize device path for %s: %v", data.Path, err)
			return err
		}
	} else {
		err = m.setStablePath(storage, &data)
		if err != nil {
			logger.Errorf("failed to set stable path for %s: %v", data.Path, err)
			return fmt.Errorf("failed to set stable disk path: %w", err)
		}
	}

	nr, err = m.createDiskRecord(ctx, &data)
	if err != nil {
		logger.Errorf("failed to create disk record for %s: %v", data.Path, err)
		return err
	}

	osdDataPath := getOSDDataPath(nr)
	logger.Infof("osd data path: %s", osdDataPath)
	revert := m.setupRevert(ctx, &data, osdDataPath)
	defer revert.Fail()

	err = m.prepareOSDData(ctx, &data, osdDataPath, nr)
	if err != nil {
		logger.Errorf("failed to prepare OSD data for %s: %v", data.Path, err)
		return err
	}

	// Check for partitions on data device unless wipe is enabled
	if storage != nil {
		err = m.checkPartitionsOnDevice(&data, storage, "data")
		if err != nil {
			return err
		}
	}

	// Check if data device is pristine unless wipe is enabled
	if storage != nil {
		err = m.checkPristineDevice(&data, "data")
		if err != nil {
			return err
		}
	}

	err = m.prepareDisk(&data, "", osdDataPath, nr)
	if err != nil {
		logger.Errorf("failed to prepare disk for %s: %v", data.Path, err)
		return fmt.Errorf("failed to prepare data device: %w", err)
	}

	err = m.generateOSDFiles(osdDataPath, nr)
	if err != nil {
		logger.Errorf("failed to generate OSD files for %s: %v", data.Path, err)
		return err
	}

	if generatedAux != nil {
		err = m.writeGeneratedAuxManifest(osdDataPath, generatedAux)
		if err != nil {
			logger.Errorf("failed to write generated aux manifest for osd.%d: %v", nr, err)
			return err
		}
	}

	err = m.bootstrapOSD(osdDataPath, nr, wal, db, storage)
	if err != nil {
		logger.Errorf("failed to bootstrap OSD %d: %v", nr, err)
		return err
	}

	err = m.registerOSD(osdDataPath, nr)
	if err != nil {
		logger.Errorf("failed to register OSD %d: %v", nr, err)
		return err
	}
	revert.Add(func() {
		_ = m.doPurge(nr)
	})

	// Only mark ready once registered, else osd.start may boot it without a device class.
	err = afero.WriteFile(m.fs, osdReadyMarkerPath(osdDataPath), []byte(""), 0600)
	if err != nil {
		return fmt.Errorf("failed to write stamp file: %w", err)
	}

	err = m.spawnOSD(nr)
	if err != nil {
		logger.Errorf("failed to spawn OSD %d: %v", nr, err)
		return err
	}

	err = m.updateTopology(ctx)
	if err != nil {
		logger.Errorf("failed to update topology after adding OSD %d: %v", nr, err)
		return err
	}

	err = m.updateFailureDomain(ctx, m.state)
	if err != nil {
		logger.Errorf("failed to update failure domain after adding OSD %d: %v", nr, err)
		return err
	}

	revert.Success()
	logger.Infof("Added osd.%d", nr)
	return nil
}

// doAddOSD is the internal implementation for adding an OSD to the cluster.
func (m *OSDManager) doAddOSD(ctx context.Context, data types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) error {
	return m.doAddOSDWithStorage(ctx, data, wal, db, nil, nil)
}

// DSLMatchResult contains the result of DSL-based device matching.
type DSLMatchResult struct {
	// MatchedDisks contains the disks that matched the DSL expression.
	MatchedDisks []api.ResourcesStorageDisk
	// DryRunDevices contains device info for OSD-only dry-run mode.
	DryRunDevices []types.DryRunDevice
	// ValidationError contains any validation error message.
	ValidationError string
}

type plannedCarrierState struct {
	Path           string
	Disk           api.ResourcesStorageDisk
	PartitionNo    uint64
	PartitionCnt   int
	RemainingSize  uint64
	ResetBeforeUse bool
}

// MatchDisksWithDSL matches available disks using a DSL expression.
// Returns matched disks or an error. If dryRun is true, returns device info without adding.
func (m *OSDManager) MatchDisksWithDSL(ctx context.Context, dslExpr string, dryRun bool) (*DSLMatchResult, error) {
	result, err := m.matchOSDDisksWithDSL(ctx, dslExpr)
	if err != nil {
		return nil, err
	}
	if result.ValidationError != "" {
		return result, nil
	}

	if dryRun {
		result.DryRunDevices = make([]types.DryRunDevice, len(result.MatchedDisks))
		for i, disk := range result.MatchedDisks {
			result.DryRunDevices[i] = types.DryRunDevice{
				Path:   dsl.GetDevicePath(disk),
				Model:  disk.Model,
				Size:   formatBytesIEC(int64(disk.Size)),
				Type:   disk.Type,
				Vendor: extractVendor(disk.Model),
			}
		}
	}

	return result, nil
}

func shortHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	dotIdx := strings.Index(hostname, ".")
	if dotIdx > 0 {
		return hostname[:dotIdx]
	}
	return hostname
}

func validateDSLExpression(input string) (dsl.Expression, error) {
	expr, err := dsl.Parse(input)
	if err != nil {
		return nil, fmt.Errorf("invalid DSL expression: %w", err)
	}
	err = dsl.Validate(expr)
	if err != nil {
		return nil, fmt.Errorf("DSL validation error: %w", err)
	}
	return expr, nil
}

func sortDisksByStablePath(disks []api.ResourcesStorageDisk) {
	sort.Slice(disks, func(i, j int) bool {
		return dsl.GetDevicePath(disks[i]) < dsl.GetDevicePath(disks[j])
	})
}

func configuredOSDPathSetForHost(configured types.Disks, memberName string) map[string]struct{} {
	paths := make(map[string]struct{}, len(configured))
	for _, disk := range configured {
		if disk.Location != memberName {
			continue
		}
		paths[disk.Path] = struct{}{}
	}
	return paths
}

func buildPathSet(disks []api.ResourcesStorageDisk) map[string]struct{} {
	paths := make(map[string]struct{}, len(disks))
	for _, disk := range disks {
		paths[dsl.GetDevicePath(disk)] = struct{}{}
	}
	return paths
}

func pathSetToSlice(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for path := range m {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func trueBoolMapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for path, enabled := range m {
		if enabled {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// localMemberName returns the cluster member name of this node. Configured
// disks record it as their location, and it can differ from the hostname.
func (m *OSDManager) localMemberName() string {
	if m.state == nil {
		return ""
	}
	return m.state.Name()
}

func (m *OSDManager) getStorageAndConfiguredDisks(ctx context.Context) (*api.ResourcesStorage, types.Disks, error) {
	storage, err := m.getStorageWithRetry()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get storage resources: %w", err)
	}
	configuredDisks, err := database.OSDQuery.List(ctx, m.state)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list configured disks: %w", err)
	}
	return storage, configuredDisks, nil
}

func (m *OSDManager) matchOSDDisksWithDSL(ctx context.Context, dslExpr string) (*DSLMatchResult, error) {
	result := &DSLMatchResult{}
	if dslExpr == "" {
		return result, nil
	}

	expr, err := validateDSLExpression(dslExpr)
	if err != nil {
		result.ValidationError = err.Error()
		return result, nil
	}

	storage, configuredDisks, err := m.getStorageAndConfiguredDisks(ctx)
	if err != nil {
		return nil, err
	}

	availableDisks, err := common.FilterAvailableDisks(storage, configuredDisks, m.localMemberName(), &common.DiskFilterConfig{
		IsMountedFunc:    m.mountChecker.IsMounted,
		IsCephDeviceFunc: m.cephDeviceChecker.IsCephDevice,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to filter available disks: %w", err)
	}

	matchedDisks, err := dsl.MatchDevices(expr, availableDisks, shortHostname())
	if err != nil {
		result.ValidationError = fmt.Sprintf("DSL evaluation error: %v", err)
		return result, nil
	}
	sortDisksByStablePath(matchedDisks)
	result.MatchedDisks = matchedDisks
	if len(result.MatchedDisks) == 0 {
		logger.Infof("OSD DSL expression matched no devices")
		return result, nil
	}

	logger.Infof("OSD DSL expression matched %d device(s): %s", len(result.MatchedDisks), strings.Join(pathSetToSlice(buildPathSet(result.MatchedDisks)), ", "))
	return result, nil
}

// auxiliaryDiskCandidateDisposition applies the WAL/DB carrier eligibility policy.
//
// Whole-disk carriers are only accepted if they are pristine, unless --wal-wipe/
// --db-wipe explicitly allows resetting them first. Carriers that already host
// MicroCeph-generated auxiliary partitions can be extended in-place, but devices
// already used for OSD data are never reused as auxiliary carriers.
func (m *OSDManager) auxiliaryDiskCandidateDisposition(path string, disk api.ResourcesStorageDisk, usage localAuxDiskUsage, wipe bool) (bool, bool, error) {
	if usage.HasData {
		logger.Debugf("Rejecting auxiliary carrier %s: device already backs OSD data", path)
		return false, false, nil
	}

	if len(disk.Partitions) == 0 {
		if usage.HasAux {
			logger.Debugf("Rejecting auxiliary carrier %s: whole-disk reuse would conflict with existing auxiliary usage", path)
			return false, false, nil
		}
		if wipe {
			logger.Debugf("Accepting auxiliary carrier %s by resetting whole disk before partitioning", path)
			return true, true, nil
		}

		isPristine, err := m.pristineChecker.IsPristineDisk(path)
		if err != nil {
			return false, false, fmt.Errorf("failed to check if auxiliary device %s is pristine: %w", path, err)
		}
		if isPristine {
			logger.Debugf("Accepting auxiliary carrier %s: pristine whole disk", path)
			return true, false, nil
		}

		logger.Debugf("Rejecting auxiliary carrier %s: whole disk is not pristine and wipe is disabled", path)
		return false, false, nil
	}

	if usage.HasAux {
		logger.Debugf("Accepting auxiliary carrier %s by appending to existing MicroCeph auxiliary partitions", path)
		return true, false, nil
	}

	if wipe {
		logger.Debugf("Accepting auxiliary carrier %s by resetting existing partition table before reuse", path)
		return true, true, nil
	}

	logger.Debugf("Rejecting auxiliary carrier %s: device has partitions and wipe is disabled", path)
	return false, false, nil
}

func (m *OSDManager) matchAuxiliaryDisksWithDSL(ctx context.Context, dslExpr string, wipe bool) ([]api.ResourcesStorageDisk, map[string]bool, error) {
	if dslExpr == "" {
		return nil, nil, nil
	}
	logger.Infof("Evaluating auxiliary DSL expression %q (wipe=%t)", dslExpr, wipe)

	expr, err := validateDSLExpression(dslExpr)
	if err != nil {
		return nil, nil, err
	}

	storage, configuredDisks, err := m.getStorageAndConfiguredDisks(ctx)
	if err != nil {
		return nil, nil, err
	}
	configuredPathSet := configuredOSDPathSetForHost(configuredDisks, m.localMemberName())
	localUsage, err := m.collectLocalAuxDiskUsage(storage)
	if err != nil {
		return nil, nil, err
	}

	candidates := make([]api.ResourcesStorageDisk, 0, len(storage.Disks))
	for _, disk := range storage.Disks {
		path := common.GetDevicePath(&disk)
		if disk.ReadOnly {
			logger.Debugf("Skipping auxiliary carrier %s: device is read-only", path)
			continue
		}
		_, ok := configuredPathSet[path]
		if ok {
			logger.Debugf("Skipping auxiliary carrier %s: device already backs a configured OSD on this host", path)
			continue
		}
		mounted, err := m.diskOrAnyPartitionMounted(disk)
		if err != nil {
			logger.Debugf("Skipping auxiliary carrier %s: mount check failed: %v", path, err)
			continue
		}
		if mounted {
			logger.Debugf("Skipping auxiliary carrier %s: disk or one of its partitions is mounted", path)
			continue
		}

		candidates = append(candidates, disk)
	}
	logger.Debugf("Auxiliary DSL expression %q has %d prefiltered candidate(s)", dslExpr, len(candidates))

	matchedDisks, err := dsl.MatchDevices(expr, candidates, shortHostname())
	if err != nil {
		return nil, nil, fmt.Errorf("DSL evaluation error: %w", err)
	}
	if len(matchedDisks) == 0 {
		logger.Infof("Auxiliary DSL expression %q matched no candidate carriers before eligibility checks", dslExpr)
	} else {
		logger.Infof("Auxiliary DSL expression %q matched %d candidate carrier(s): %s", dslExpr, len(matchedDisks), strings.Join(pathSetToSlice(buildPathSet(matchedDisks)), ", "))
	}

	filteredMatches := make([]api.ResourcesStorageDisk, 0, len(matchedDisks))
	resetBeforeUse := map[string]bool{}
	for _, disk := range matchedDisks {
		path := common.GetDevicePath(&disk)
		usage := localUsage[path]
		eligible, reset, err := m.auxiliaryDiskCandidateDisposition(path, disk, usage, wipe)
		if err != nil {
			return nil, nil, err
		}
		if !eligible {
			continue
		}
		filteredMatches = append(filteredMatches, disk)
		if reset {
			resetBeforeUse[path] = true
		}
	}

	sortDisksByStablePath(filteredMatches)
	if len(filteredMatches) == 0 {
		logger.Infof("Auxiliary DSL expression %q produced no eligible carriers after filtering", dslExpr)
		return filteredMatches, resetBeforeUse, nil
	}

	logger.Infof("Auxiliary DSL expression %q produced %d eligible carrier(s): %s", dslExpr, len(filteredMatches), strings.Join(pathSetToSlice(buildPathSet(filteredMatches)), ", "))
	resetPaths := trueBoolMapKeys(resetBeforeUse)
	if len(resetPaths) > 0 {
		logger.Infof("Auxiliary DSL expression %q will reset carriers before use: %s", dslExpr, strings.Join(resetPaths, ", "))
	}
	return filteredMatches, resetBeforeUse, nil
}

func diskUsedBytes(disk api.ResourcesStorageDisk) uint64 {
	var used uint64
	for _, part := range disk.Partitions {
		used += part.Size
	}
	if used > disk.Size {
		return disk.Size
	}
	return used
}

func nextPartitionNumber(disk api.ResourcesStorageDisk) uint64 {
	// sfdisk --append reuses the first vacant GPT slot, not max(slot)+1.
	for next := uint64(1); ; next++ {
		occupied := false
		for _, part := range disk.Partitions {
			if part.Partition == next {
				occupied = true
				break
			}
		}
		if !occupied {
			return next
		}
	}
}

func (m *OSDManager) buildDSLDryRunPlan(ctx context.Context, req types.DisksPost) types.DiskAddResponse {
	plan, err := m.buildDSLProvisionPlan(ctx, req)
	if err != nil {
		return types.DiskAddResponse{ValidationError: err.Error()}
	}
	return dryRunResponseFromProvisionPlan(plan)
}

// AddDisksWithDSL adds disks matching a DSL expression as OSDs.
// If dryRun is true, returns matched devices without adding them.
func (m *OSDManager) AddDisksWithDSL(ctx context.Context, dslExpr string, encrypt bool, wipe bool, dryRun bool) types.DiskAddResponse {
	return m.AddDisksWithDSLRequest(ctx, types.DisksPost{
		OSDMatch: dslExpr,
		Encrypt:  encrypt,
		Wipe:     wipe,
		DryRun:   dryRun,
	})
}

// AddDisksWithDSLRequest handles OSD DSL execution and WAL/DB dry-run planning.
func (m *OSDManager) AddDisksWithDSLRequest(ctx context.Context, req types.DisksPost) types.DiskAddResponse {
	err := m.checkStorageEligibility(ctx)
	if err != nil {
		return types.DiskAddResponse{ValidationError: err.Error()}
	}

	if req.WALMatch != "" || req.DBMatch != "" {
		if req.DryRun {
			return m.buildDSLDryRunPlan(ctx, req)
		}
		plan, err := m.buildDSLProvisionPlan(ctx, req)
		if err != nil {
			return types.DiskAddResponse{ValidationError: err.Error()}
		}
		return m.executeDSLProvisionPlan(ctx, plan, req)
	}

	result, err := m.MatchDisksWithDSL(ctx, req.OSDMatch, req.DryRun)
	if err != nil {
		return types.DiskAddResponse{ValidationError: err.Error()}
	}
	if result.ValidationError != "" {
		return types.DiskAddResponse{ValidationError: result.ValidationError}
	}
	if req.DryRun {
		return types.DiskAddResponse{DryRunDevices: result.DryRunDevices}
	}
	if len(result.MatchedDisks) == 0 {
		return types.DiskAddResponse{}
	}

	disks := make([]types.DiskParameter, len(result.MatchedDisks))
	for i, disk := range result.MatchedDisks {
		disks[i] = types.DiskParameter{
			Path:     dsl.GetDevicePath(disk),
			Encrypt:  req.Encrypt,
			Wipe:     req.Wipe,
			LoopSize: 0,
		}
	}
	return m.addBulkDisks(ctx, disks, nil, nil)
}

// extractVendor extracts the vendor name from a model string.
func extractVendor(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if idx := strings.IndexAny(model, " \t"); idx > 0 {
		return model[:idx]
	}
	if idx := strings.Index(model, "_"); idx > 0 {
		return model[:idx]
	}
	return model
}

// formatBytesIEC formats bytes using IEC units (KiB, MiB, GiB, etc.)
func formatBytesIEC(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// AddDisksWithDSLWrapper is a public wrapper for DSL-based disk addition.
func AddDisksWithDSL(ctx context.Context, s mcTypes.State, dslExpr string, encrypt bool, wipe bool, dryRun bool) types.DiskAddResponse {
	return NewOSDManager(s).AddDisksWithDSL(ctx, dslExpr, encrypt, wipe, dryRun)
}

// AddDisksWithDSLRequest is a public wrapper for DSL-based dry-run planning and execution.
func AddDisksWithDSLRequest(ctx context.Context, s mcTypes.State, req types.DisksPost) types.DiskAddResponse {
	return NewOSDManager(s).AddDisksWithDSLRequest(ctx, req)
}

// AddLoopBackOSDs adds OSDs backed by loopback files using a one-off manager.
func AddLoopBackOSDs(ctx context.Context, s mcTypes.State, spec string) error {
	return NewOSDManager(s).addLoopBackOSDs(ctx, spec)
}

// AddBulkDisks adds multiple disks using a one-off manager.
func AddBulkDisks(ctx context.Context, s mcTypes.State, disks []types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) types.DiskAddResponse {
	return NewOSDManager(s).addBulkDisks(ctx, disks, wal, db)
}

// AddSingleDisk adds a single disk using a one-off manager.
func AddSingleDisk(ctx context.Context, s mcTypes.State, disk types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) types.DiskAddReport {
	return NewOSDManager(s).addSingleDisk(ctx, disk, wal, db)
}

// AddOSD adds an OSD using a one-off manager.
func AddOSD(ctx context.Context, s mcTypes.State, data types.DiskParameter, wal *types.DiskParameter, db *types.DiskParameter) error {
	return NewOSDManager(s).addOSD(ctx, data, wal, db)
}

// ListOSD lists current OSD disks
func ListOSD(ctx context.Context, s mcTypes.State) (types.Disks, error) {
	return database.OSDQuery.List(ctx, s)
}

// RemoveOSD removes an OSD disk
func RemoveOSD(ctx context.Context, s interfaces.StateInterface, osd int64, bypassSafety bool, timeout int64) error {
	err := doRemoveOSD(ctx, s, osd, bypassSafety)
	if err != nil {
		// Checking if the error is a context deadline exceeded error
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("timeout (%ds) reached while removing osd.%d, abort", timeout, osd)
		}
		return err
	}
	return nil

}

// sanityCheck checks if input is valid
func sanityCheck(ctx context.Context, s interfaces.StateInterface, osd int64) error {
	// check osd is positive
	if osd < 0 {
		return fmt.Errorf("OSD must be a positive integer")
	}

	// check if the OSD exists in the database
	exists, err := database.OSDQuery.HaveOSD(ctx, s.ClusterState(), osd)
	if err != nil {
		return err
	}
	if !exists {
		return api.StatusErrorf(http.StatusNotFound, "osd.%d not found", osd)
	}
	return nil
}

// IsDowngradeNeeded checks if we need to downgrade the failure domain from 'host' to 'osd' level
// if we remove the given OSD. An absent host rule is not an error: adopted
// clusters (AdoptBootstrapper) and legacy clusters that never switched to host
// failure domain don't have the rule, and such clusters are by definition not
// on host failure domain, so no downgrade is needed.
func IsDowngradeNeeded(ctx context.Context, s interfaces.StateInterface, osd int64) (bool, error) {
	currentRule, err := getDefaultCrushRule()
	if err != nil {
		return false, err
	}
	hostExists, err := hasCrushRuleStrict("microceph_auto_host")
	if err != nil {
		return false, fmt.Errorf("failed to list crush rules: %w", err)
	}
	if !hostExists {
		logger.Infof("No microceph_auto_host rule, no need to downgrade auto failure domain")
		return false, nil
	}
	hostRule, err := getCrushRuleID("microceph_auto_host")
	if err != nil {
		return false, err
	}
	if currentRule != hostRule {
		// either we're at 'osd' level or we're using a custom rule
		// in both cases we won't downgrade
		logger.Infof("No need to downgrade auto failure domain, current rule is %v", currentRule)
		return false, nil
	}
	numNodes, err := database.MemberCounter.CountExclude(ctx, s.ClusterState(), osd)
	logger.Infof("Number of nodes excluding osd.%v: %v", osd, numNodes)
	if err != nil {
		return false, err
	}
	if numNodes < 3 { // need to scale down
		return true, nil
	}
	return false, nil
}

// getOSDHostAZ returns the availability zone for the host that owns the given OSD.
// Returns empty string if the host has no AZ configured.
func getOSDHostAZ(ctx context.Context, s interfaces.StateInterface, osd int64) (string, error) {
	disks, err := database.OSDQuery.List(ctx, s.ClusterState())
	if err != nil {
		return "", fmt.Errorf("failed to list disks: %w", err)
	}

	var hostname string
	for _, disk := range disks {
		if disk.OSD == osd {
			hostname = disk.Location
			break
		}
	}
	if hostname == "" {
		return "", fmt.Errorf("osd.%d not found in database", osd)
	}

	data, err := getAZData(ctx, s.ClusterState(), hostname)
	if err != nil {
		return "", err
	}
	return data.hostAZ, nil
}

// IsRackDegradeBlocked checks if removing the given OSD would drop the number of
// AZs with OSDs below 3 while the cluster uses rack-level failure domain.
// Unlike host->osd downgrade, rack degradation is not supported — the removal is blocked.
func IsRackDegradeBlocked(ctx context.Context, s interfaces.StateInterface, osd int64) (bool, error) {
	onRack, err := IsOnRackRule()
	if err != nil {
		return false, err
	}
	if !onRack {
		return false, nil
	}

	// We're on rack failure domain. Find which AZ this OSD belongs to.
	osdAZ, err := getOSDHostAZ(ctx, s, osd)
	if err != nil {
		return false, err
	}
	if osdAZ == "" {
		return false, nil
	}

	// Get all unique AZs from host_tags (only uniqueAZs is used here).
	data, err := getAZData(ctx, s.ClusterState(), "")
	if err != nil {
		return false, err
	}

	// Fetch the CRUSH tree once for both AZ counting and per-rack OSD counting.
	nodes, err := getOSDTreeNodes(ctx)
	if err != nil {
		return false, err
	}

	// Count how many AZs currently have OSDs.
	activeAZs := countAZsWithOSDs(nodes, data.uniqueAZs, "")

	// If more than 3 AZs have OSDs, losing one still leaves enough.
	if activeAZs > 3 {
		return false, nil
	}

	// 3 or fewer AZs have OSDs. Check if this OSD is the last one in its AZ rack.
	if countOSDsInAZRack(nodes, osdAZ) <= 1 {
		return true, nil
	}

	return false, nil
}

// markDiskRemovingFunc and clearDiskRemovingFunc are injectable wrappers for
// the dqlite writes flagging an OSD's disk row as being removed (and the
// rollback of that flag).
var markDiskRemovingFunc = func(ctx context.Context, s mcTypes.State, osd int64) error {
	return s.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return database.MarkDiskRemoving(ctx, tx, osd)
	})
}

var clearDiskRemovingFunc = func(ctx context.Context, s mcTypes.State, osd int64) error {
	return s.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return database.ClearDiskRemoving(ctx, tx, osd)
	})
}

// listRemovingDisksFunc is the injectable wrapper for listing the local
// member's disk rows flagged as removing before the given time.
var listRemovingDisksFunc = func(ctx context.Context, s mcTypes.State, markedBefore int64) ([]int64, error) {
	var osds []int64
	err := s.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		osds, err = database.ListRemovingDisks(ctx, tx, s.Name(), markedBefore)
		return err
	})
	return osds, err
}

// removingFlagReconcileInterval and removingFlagReconcileAttempts bound the
// startup reconciliation of stale removal flags; they are vars so tests can
// shorten them.
var (
	removingFlagReconcileInterval = 30 * time.Second
	removingFlagReconcileAttempts = 20
)

// reconcileStaleRemovingDisks clears removal flags left on this member's
// disk rows by a daemon crash mid-removal, retrying while the monitors come
// up. It runs once per daemon start, off the OnStart hook.
func reconcileStaleRemovingDisks(ctx context.Context, s interfaces.StateInterface, daemonStart time.Time) {
	for attempt := 0; attempt < removingFlagReconcileAttempts; attempt++ {
		done, err := reconcileStaleRemovingDisksOnce(ctx, s, daemonStart)
		if err != nil {
			logger.Warnf("failed to reconcile stale disk removal flags (attempt %d/%d): %v", attempt+1, removingFlagReconcileAttempts, err)
		}
		if done {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(removingFlagReconcileInterval):
		}
	}
	logger.Warnf("gave up reconciling stale disk removal flags after %d attempts; the next daemon start retries", removingFlagReconcileAttempts)
}

// reconcileStaleRemovingDisksOnce performs one reconciliation pass and
// reports whether it is done. At daemon start no local removal can be in
// flight, so a row flagged before daemonStart is certainly stale: if its OSD
// is still in Ceph the interrupted removal rolled back and the OSD must
// count for failure domain scaling again; if the OSD is gone it was purged
// and the row stays flagged until the removal is retried and deletes it.
// The listing and the clearing run under the cluster-wide failure domain
// transition lock: they change the inputs of the scaling counts, and a
// removal starting on this member re-marks under the same lock.
func reconcileStaleRemovingDisksOnce(ctx context.Context, s interfaces.StateInterface, daemonStart time.Time) (bool, error) {
	m := NewOSDManager(s.ClusterState())
	cutoff := daemonStart.UnixNano()

	// Fast path: nothing flagged, no lock and no ceph calls needed.
	marked, err := listRemovingDisksFunc(ctx, s.ClusterState(), cutoff)
	if err != nil {
		return false, err
	}
	if len(marked) == 0 {
		return true, nil
	}

	err = serializedFailureDomainTransition(ctx, s.ClusterState(), func() error {
		// Re-list under the lock: removals starting on this member mark
		// under the same lock, and their fresh flags are anyway past the
		// cutoff.
		marked, err := listRemovingDisksFunc(ctx, s.ClusterState(), cutoff)
		if err != nil {
			return err
		}
		for _, osd := range marked {
			present, err := m.haveOSDInCeph(osd)
			if err != nil {
				return fmt.Errorf("failed to check if flagged osd.%d is still in Ceph: %w", osd, err)
			}
			if !present {
				logger.Infof("osd.%d is gone from Ceph; its disk row stays flagged as removing until the removal is retried", osd)
				continue
			}
			logger.Infof("clearing stale removing flag of osd.%d left by an interrupted removal", osd)
			err = clearDiskRemovingFunc(ctx, s.ClusterState(), osd)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// A busy transition lock is transient: simply retry later.
		if errors.Is(err, ErrFailureDomainTransitionBusy) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// scaleDownFailureDomain scales down the failure domain from 'host' to 'osd' level.
// The downgrade decision and the rule updates run under the cluster-wide failure
// domain transition lock: the node count that justifies the downgrade is only
// valid while no other member concurrently switches rules. A busy lock aborts
// the removal before any destructive step, so the operator can simply retry.
func scaleDownFailureDomain(ctx context.Context, s interfaces.StateInterface, osd int64) error {
	m := NewOSDManager(s.ClusterState())
	err := serializedFailureDomainTransition(ctx, s.ClusterState(), func() error {
		// Commit the OSD's removal state under the transition lock, before
		// any placement change: the failure domain scaling counts exclude
		// removing OSDs, so a concurrent disk add on another member cannot
		// count this drained-but-not-yet-deleted OSD as a remaining host and
		// switch pools back to the wider failure domain being torn down here.
		err := markDiskRemovingFunc(ctx, s.ClusterState(), osd)
		if err != nil {
			return fmt.Errorf("failed to commit removal state of osd.%d: %w", osd, err)
		}
		needDowngrade, err := IsDowngradeNeeded(ctx, s, osd)
		if err != nil {
			return err
		}
		logger.Debugf("Downgrade needed: %v", needDowngrade)
		if !needDowngrade {
			return nil
		}
		err = m.switchFailureDomain("host", "osd")
		if err != nil {
			return fmt.Errorf("failed to switch failure domain: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to run serialized failure domain scale-down: %w", err)
	}
	return nil
}

// reweightOSD reweights the given OSD to the given weight
func (m *OSDManager) reweightOSD(ctx context.Context, osd int64, weight float64) {
	logger.Debugf("Reweighting osd.%d to %f", osd, weight)
	_, err := m.runner.RunCommand(
		"ceph", "osd", "crush", "reweight",
		fmt.Sprintf("osd.%d", osd),
		fmt.Sprintf("%f", weight),
	)
	if err != nil {
		// only log a warn, don't treat fail to reweight as a fatal error
		logger.Warnf("Failed to reweight osd.%d: %v", osd, err)
	}
}

func (m *OSDManager) doPurge(osd int64) error {
	// run ceph osd purge command
	_, err := m.runner.RunCommand(
		"ceph", "osd", "purge", fmt.Sprintf("osd.%d", osd),
		"--yes-i-really-mean-it",
	)
	return err
}

// isOSDNotDownError reports whether err is the monitors' refusal to purge an OSD that is still
// marked up: "Error EBUSY: osd.N is not `down`." The message is matched, not the exit status of the
// ceph CLI.
func isOSDNotDownError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is not `down`")
}

// purgeWithRetries runs `ceph osd purge` with an exponential backoff between attempts. The OSD
// process is gone by now, so when the monitors refuse because they still have the OSD up, it is
// marked down again: its first boot can be committed after the earlier down.
func (m *OSDManager) purgeWithRetries(osd int64) error {
	var err error
	retries := 10

	for i := 0; i < retries; i++ {
		err = m.doPurge(osd)
		if err == nil {
			return nil
		}
		if i == retries-1 {
			// Out of attempts: nothing left to re-down for and no reason to sleep.
			break
		}
		if isOSDNotDownError(err) {
			logger.Infof("osd.%d is still up in the OSD map, marking it down again", osd)
			downErr := m.downOSD(osd)
			if downErr != nil {
				// The next purge attempt reports whether the OSD is still up.
				logger.Warnf("Failed to mark osd.%d down before retrying the purge: %v", osd, downErr)
			}
		}
		// Retry on any failure with a backoff, not only on that refusal.
		backoff := time.Duration(math.Pow(2, float64(i))) * time.Millisecond * 100
		logger.Infof("Purge attempt %d failed: %v, retrying in %v", i+1, err, backoff)
		purgeRetrySleepFunc(backoff)
	}

	logger.Errorf("Failed to purge osd.%d: %v", osd, err)
	return fmt.Errorf("failed to purge osd.%d: %w", osd, err)
}

// purgeOSD purges the OSD and checks that its id is really gone from the OSD map. The OSD process
// must be stopped before it is called: a running OSD marks itself up again, so neither marking it
// down nor purging it would stick.
func (m *OSDManager) purgeOSD(osd int64) error {
	logger.Infof("Purging osd.%d", osd)

	// A boot message the OSD sent before it was stopped can still be committed together with, or
	// after, the purge. That brings the id back as an up OSD without a process, so check the OSD
	// map and, if the id is there, mark it down and purge once more.
	const purgeRounds = 2
	for round := 1; round <= purgeRounds; round++ {
		err := m.purgeWithRetries(osd)
		if err != nil {
			return err
		}

		inMap, err := m.haveOSDInOSDMap(osd)
		if err != nil {
			return fmt.Errorf("failed to check that osd.%d was purged: %w", osd, err)
		}
		if !inMap {
			logger.Infof("osd.%d purged", osd)
			return nil
		}
		if round < purgeRounds {
			logger.Warnf("osd.%d is still in the OSD map after it was purged, marking it down and purging it again", osd)
			err = m.downOSD(osd)
			if err != nil {
				return err
			}
		}
	}

	logger.Errorf("osd.%d is still in the OSD map after %d purges", osd, purgeRounds)
	return fmt.Errorf("osd.%d is still in the OSD map after %d purges", osd, purgeRounds)
}

func (m *OSDManager) wipeDevice(ctx context.Context, path string) {
	var err error
	logger.Infof("wipeDevice %s", path)
	// wipe the device, retry with exponential backoff
	retries := 8
	var backoff time.Duration
	for i := 0; i < retries; i++ {
		err = m.timeoutWipe(path)
		if err == nil {
			// Success: break the retry loop
			break
		}
		// wipe failed - retry after a delay, and make delay exponential
		logger.Infof("Wipe failed %v, retrying in %v", err, backoff)
		backoff = time.Duration(math.Pow(2, float64(i))) * time.Millisecond * 100
		time.Sleep(backoff)
	}
	if err != nil {
		// log a warning, but don't treat wipe failure as a fatal error
		// e.g. if the device is broken, we still want to remove it from the cluster
		logger.Warnf("Fault during device wipe: %v", err)
	}
}

// timeoutWipe wipes the given device with a timeout, in order not to hang on broken disks
func (m *OSDManager) timeoutWipe(path string) error {
	logger.Infof("timeoutWipe device %s", path)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := m.runner.RunCommandContext(
		ctx,
		"ceph-bluestore-tool", "zap-device",
		"--dev", path,
		"--yes-i-really-really-mean-it",
	)
	logger.Infof("Wipe command finished, err: %v", err)
	return err
}

func doRemoveOSD(ctx context.Context, s interfaces.StateInterface, osd int64, bypassSafety bool) (retErr error) {
	var err error
	m := NewOSDManager(s.ClusterState())

	// general sanity
	err = sanityCheck(ctx, s, osd)
	if err != nil {
		return err
	}
	// Upgrade legacy WAL/DB ownership records before purging the OSD, while
	// its device links are still available to verify the partition identity.
	err = m.migrateGeneratedAuxManifest(getOSDDataPath(osd))
	if err != nil {
		return fmt.Errorf("failed to migrate generated WAL/DB partitions for osd.%d: %w", osd, err)
	}

	if !bypassSafety {
		// check: at least 3 OSDs
		err = checkMinOSDs(ctx, s, osd)
		if err != nil {
			return err
		}
	}

	err = scaleDownFailureDomain(ctx, s, osd)
	if err != nil {
		return err
	}
	// scaleDownFailureDomain flagged the OSD's disk row as removing under the
	// transition lock. If the removal fails from here on, restore the row's
	// eligibility for the failure domain scaling counts — but only after
	// verifying the OSD is still in Ceph, i.e. the removal really rolled
	// back: a purged OSD must stay excluded until a retry completes the
	// removal and deletes the row.
	defer func() {
		if retErr == nil {
			return
		}
		present, checkErr := m.haveOSDInCeph(osd)
		if checkErr != nil {
			logger.Warnf("Failed to check if osd.%d is still in Ceph after a failed removal; its disk row stays flagged as removing: %v", osd, checkErr)
			return
		}
		if !present {
			logger.Infof("osd.%d is gone from Ceph; its disk row stays flagged as removing until a retry completes the removal", osd)
			return
		}
		// The request context may be canceled by the time the removal fails;
		// use a detached, bounded context for the rollback write.
		clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		clearErr := clearDiskRemovingFunc(clearCtx, s.ClusterState(), osd)
		if clearErr != nil {
			logger.Warnf("Failed to clear the removing flag of osd.%d after a rolled-back removal: %v", osd, clearErr)
		}
	}()

	// check if the osd is still in the cluster -- if we're being re-run, it might not be
	isPresent, err := m.haveOSDInCeph(osd)
	if err != nil {
		return fmt.Errorf("failed to check if osd.%d is present in Ceph: %w", osd, err)
	}
	if !isPresent {
		logger.Infof("osd.%d is not yet present in Ceph tree; removal will stop local state first and re-check", osd)
	}
	// reweight/drain data
	if isPresent {
		m.reweightOSD(ctx, osd, 0)
	}
	// perform safety check for stopping
	if isPresent && !bypassSafety {
		err = m.safetyCheckStop([]int64{osd})
		if err != nil {
			return err
		}
	}
	// take the OSD out; it is marked down once its process is gone, see below
	if isPresent {
		err = m.outOSD(osd)
		if err != nil {
			return err
		}
	}
	// Stop-gap until we have per-OSD systemd units: suppress the per-OSD ready marker before
	// stopping the shared microceph.osd service so systemd restarts cannot immediately respawn
	// the OSD we are trying to remove.
	restoreAutostart, autostartSuppressed, err := m.suppressOSDAutostart(osd)
	if err != nil {
		return fmt.Errorf("failed to suppress autostart for osd.%d before removal: %w", osd, err)
	}
	restoreAutostartOnError := true
	defer func() {
		if !autostartSuppressed || !restoreAutostartOnError || retErr == nil {
			return
		}
		err := restoreAutostart()
		if err != nil {
			logger.Warnf("Failed to restore autostart marker for osd.%d after removal failure: %v", osd, err)
		}
	}()

	// stop the OSD process before touching local storage, even if the OSD is not yet visible in Ceph.
	// An OSD whose process is already gone, e.g. after its disk failed, counts as stopped.
	err = m.killOSD(osd)
	if err != nil {
		return fmt.Errorf("failed to stop osd.%d, not marking it down: %w", osd, err)
	}
	// Mark the OSD down only now that its process is gone. A down does not stick while the process
	// runs: a running OSD marks itself up again, and one that is still booting is not up in the
	// committed map yet, so the down changes nothing and its boot is committed after it. Purge is
	// then refused ("osd.N is not down") or the purged id returns to the OSD map.
	if isPresent {
		err = m.downOSD(osd)
		if err != nil {
			return err
		}
	}
	if !isPresent {
		isPresent, err = m.waitForOSDPresence(osd, osdPresenceRetryWindow)
		if err != nil {
			return fmt.Errorf("failed to re-check if osd.%d is present in Ceph after local stop: %w", osd, err)
		}
		if isPresent {
			logger.Infof("osd.%d appeared in Ceph tree during removal; proceeding with cluster removal steps", osd)
			m.reweightOSD(ctx, osd, 0)
			if !bypassSafety {
				err = m.safetyCheckStop([]int64{osd})
				if err != nil {
					return err
				}
			}
			err = m.outDownOSD(osd)
			if err != nil {
				return err
			}
		}
	}
	// An id can be in the OSD map without being in the CRUSH tree, as when an earlier removal failed
	// because a purged id came back. Take it down and purge it as well, or this removal would report
	// success and leave the id in the OSD map.
	inOSDMapOnly := false
	if !isPresent {
		inOSDMapOnly, err = m.haveOSDInOSDMap(osd)
		if err != nil {
			return fmt.Errorf("failed to check if osd.%d is in the OSD map: %w", osd, err)
		}
		if inOSDMapOnly {
			logger.Infof("osd.%d is in the OSD map but not in the CRUSH tree; marking it down and purging it", osd)
			err = m.downOSD(osd)
			if err != nil {
				return err
			}
		}
	}
	// From this point onward we are committed to local teardown. Keep autostart suppressed on any
	// later failure so the shared OSD service cannot race the cleanup by respawning this OSD.
	restoreAutostartOnError = false

	// Check safety for every OSD we are about to purge, including ids absent from the CRUSH tree.
	if (isPresent || inOSDMapOnly) && !bypassSafety {
		err = m.safetyCheckDestroy(osd)
		if err != nil {
			return err
		}
	}
	// purge the OSD
	if isPresent || inOSDMapOnly {
		err = m.purgeOSD(osd)
		if err != nil {
			return err
		}
	}

	err = m.clearPrimaryStorage(ctx, s, osd)
	if err != nil {
		// log error but don't fail, we still want to remove the OSD from the cluster
		logger.Errorf("Failed to clear primary storage for osd.%d: %v", osd, err)
	}

	err = m.cleanupGeneratedAuxDevices(ctx, getOSDDataPath(osd), osd)
	if err != nil {
		return fmt.Errorf("failed to clean generated WAL/DB partitions for osd.%d: %w", osd, err)
	}

	// Remove osd config
	err = m.removeOSDConfig(osd)
	if err != nil {
		return err
	}
	// Remove db entry
	err = database.OSDQuery.Delete(ctx, s.ClusterState(), osd)
	if err != nil {
		logger.Errorf("Failed to remove osd.%d from database: %v", osd, err)
		return fmt.Errorf("failed to remove osd.%d from database: %w", osd, err)
	}
	return nil
}

func (m *OSDManager) clearPrimaryStorage(ctx context.Context, s interfaces.StateInterface, osd int64) error {
	path, err := database.OSDQuery.Path(ctx, s.ClusterState(), osd)
	if err != nil {
		return err
	}

	var fileInfo os.FileInfo
	lfs, ok := m.fs.(afero.Lstater)
	if !ok {
		logger.Errorf("%T does not implement afero.Lstater", m.fs)
		return fmt.Errorf("filesystem does not support lstat: %T", m.fs)
	}
	fileInfo, _, err = lfs.LstatIfPossible(path) // ignore "was lstat used" flag
	if err != nil {
		return err
	}

	// Typically we'll be dealing with a symlink, but lets check for safety
	if fileInfo.Mode()&os.ModeSymlink != 0 {
		fileInfo, err = m.fs.Stat(path) // Follow the symlink
		if err != nil {
			return err
		}
	}
	if fileInfo.Mode()&os.ModeDevice != 0 {
		// wipe the device
		m.wipeDevice(ctx, path)
	}
	// backing files etc. are being removed later along with config
	return nil
}

func checkMinOSDs(ctx context.Context, s interfaces.StateInterface, osd int64) error {
	// check if we have at least 3 OSDs post-removal
	disks, err := database.OSDQuery.List(ctx, s.ClusterState())
	if err != nil {
		return err
	}
	if len(disks) <= 3 {
		return fmt.Errorf("cannot remove osd.%d we need at least 3 OSDs, have %d", osd, len(disks))
	}
	return nil
}

// outOSD takes the OSD out of the cluster.
func (m *OSDManager) outOSD(osd int64) error {
	_, err := m.runner.RunCommand("ceph", "osd", "out", fmt.Sprintf("osd.%d", osd))
	if err != nil {
		logger.Errorf("Failed to take osd.%d out: %v", osd, err)
		return fmt.Errorf("failed to take osd.%d out: %w", osd, err)
	}
	return nil
}

// downOSD marks the OSD down. It only sticks once the OSD process is gone, a running OSD marks
// itself up again.
func (m *OSDManager) downOSD(osd int64) error {
	_, err := m.runner.RunCommand("ceph", "osd", "down", fmt.Sprintf("osd.%d", osd))
	if err != nil {
		logger.Errorf("Failed to take osd.%d down: %v", osd, err)
		return fmt.Errorf("failed to take osd.%d down: %w", osd, err)
	}
	return nil
}

// outDownOSD takes the OSD out and then down. Only call it once the OSD process is gone.
func (m *OSDManager) outDownOSD(osd int64) error {
	err := m.outOSD(osd)
	if err != nil {
		return err
	}
	return m.downOSD(osd)
}

func setOsdNooutFlag(set bool) error {
	var command string

	switch set {
	case true:
		command = "set"
	case false:
		command = "unset"
	}

	_, err := common.ProcessExec.RunCommand("ceph", "osd", command, "noout")
	if err != nil {
		logger.Errorf("failed to %s noout flag: %v", command, err)
		return fmt.Errorf("failed to %s noout flag: %w", command, err)
	}
	return nil
}

func isOsdNooutSet() (bool, error) {
	output, err := common.ProcessExec.RunCommand("ceph", "osd", "dump", "-f", "json")
	if err != nil {
		logger.Errorf("failed to dump osd info: %v", err)
		return false, fmt.Errorf("failed to dump osd info: %w", err)
	}
	logger.Infof("osd dump: %s", output)

	flags := gjson.Get(output, "flags_set")
	logger.Debugf("osd flags_set: %v", flags)
	for _, flag := range flags.Array() {
		if flag.String() == "noout" {
			return true, nil
		}
	}
	logger.Debugf("noout flag not found in flags_set")
	return false, nil
}

func (m *OSDManager) safetyCheckStop(osds []int64) error {
	var safeStop bool

	retries := 16
	var backoff time.Duration

	for i := 0; i < retries; i++ {
		safeStop = m.testSafeStop(osds)
		if safeStop {
			// Success: break the retry loop
			break
		}
		backoff = time.Duration(math.Pow(2, float64(i))) * time.Millisecond * 100
		logger.Infof("osd.%v not ok to stop, retrying in %v", osds, backoff)
		time.Sleep(backoff)
	}
	if !safeStop {
		logger.Errorf("osd.%v failed to reach ok-to-stop", osds)
		return fmt.Errorf("osd.%d failed to reach ok-to-stop", osds)
	}
	logger.Infof("osd.%d ok to stop", osds)
	return nil
}

func (m *OSDManager) safetyCheckDestroy(osd int64) error {
	var safeDestroy bool

	retries := 16
	var backoff time.Duration

	for i := 0; i < retries; i++ {
		safeDestroy = m.testSafeDestroy(osd)
		if safeDestroy {
			// Success: break the retry loop
			break
		}
		backoff = time.Duration(math.Pow(2, float64(i))) * time.Millisecond * 100
		logger.Infof("osd.%d not safe to destroy, retrying in %v", osd, backoff)
		time.Sleep(backoff)
	}
	if !safeDestroy {
		logger.Errorf("osd.%d failed to reach safe-to-destroy", osd)
		return fmt.Errorf("osd.%d failed to reach safe-to-destroy", osd)
	}
	logger.Infof("osd.%d safe to destroy", osd)
	return nil
}

func (m *OSDManager) testSafeDestroy(osd int64) bool {
	// run ceph osd safe-to-destroy
	_, err := m.runner.RunCommand("ceph", "osd", "safe-to-destroy", fmt.Sprintf("osd.%d", osd))
	return err == nil
}

func (m *OSDManager) testSafeStop(osds []int64) bool {
	// run ceph osd ok-to-stop
	args := []string{"osd", "ok-to-stop"}
	for _, osd := range osds {
		args = append(args, fmt.Sprintf("osd.%d", osd))
	}
	_, err := m.runner.RunCommand("ceph", args...)
	return err == nil
}

func (m *OSDManager) removeOSDConfig(osd int64) error {
	dataPath := filepath.Join(os.Getenv("SNAP_COMMON"), "data")
	osdDataPath := filepath.Join(dataPath, "osd", fmt.Sprintf("ceph-%d", osd))
	err := m.fs.RemoveAll(osdDataPath)
	if err != nil {
		logger.Errorf("Failed to remove osd.%d config: %v", osd, err)
		return fmt.Errorf("failed to remove osd.%d config: %w", osd, err)
	}
	return nil
}

type Node struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type JSONData struct {
	Nodes []Node `json:"nodes"`
}

// haveOSDInCeph checks if the given OSD is present in the ceph cluster
func (m *OSDManager) haveOSDInCeph(osd int64) (bool, error) {
	// run ceph osd tree
	out, err := m.runner.RunCommand("ceph", "osd", "tree", "-f", "json")
	if err != nil {
		logger.Errorf("Failed to get ceph osd tree: %v", err)
		return false, fmt.Errorf("failed to get ceph osd tree: %w", err)
	}
	// parse the json output
	var tree JSONData
	err = json.Unmarshal([]byte(out), &tree)
	if err != nil {
		logger.Errorf("Failed to parse ceph osd tree: %v", err)
		return false, fmt.Errorf("failed to parse ceph osd tree: %w", err)
	}
	// query the tree for the given OSD
	for _, node := range tree.Nodes {
		if node.Type == "osd" && node.ID == osd {
			return true, nil
		}
	}
	return false, nil
}

// haveOSDInOSDMap checks if the given OSD id exists in the OSD map. Unlike haveOSDInCeph, which
// only reads the nodes of the CRUSH tree, this also sees an id that is not in the CRUSH map.
func (m *OSDManager) haveOSDInOSDMap(osd int64) (bool, error) {
	out, err := m.runner.RunCommand("ceph", "osd", "ls", "-f", "json")
	if err != nil {
		logger.Errorf("Failed to list the OSDs in the OSD map: %v", err)
		return false, fmt.Errorf("failed to list the OSDs in the OSD map: %w", err)
	}
	var ids []int64
	err = json.Unmarshal([]byte(out), &ids)
	if err != nil {
		logger.Errorf("Failed to parse ceph osd ls: %v", err)
		return false, fmt.Errorf("failed to parse ceph osd ls: %w", err)
	}
	for _, id := range ids {
		if id == osd {
			return true, nil
		}
	}
	return false, nil
}

var (
	osdKillGracePeriod      = 10 * time.Second
	osdKillForceGracePeriod = 5 * time.Second
	osdKillPollInterval     = 250 * time.Millisecond
	osdPresenceRetryWindow  = 5 * time.Second
	osdPresencePollInterval = 250 * time.Millisecond
	// purgeRetrySleepFunc is the sleep function used between purgeOSD retry attempts.
	// Replaced in tests to avoid slow backoff delays.
	purgeRetrySleepFunc = time.Sleep
)

func isExitCode(err error, code int) bool {
	var exitError *exec.ExitError
	return errors.As(err, &exitError) && exitError.ExitCode() == code
}

func (m *OSDManager) waitForOSDExit(cmdline string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		_, err := m.runner.RunCommand("pgrep", "-f", cmdline)
		if err != nil {
			if isExitCode(err, 1) {
				return true, nil
			}
			return false, fmt.Errorf("failed to query OSD process state for %q: %w", cmdline, err)
		}

		if time.Now().After(deadline) {
			return false, nil
		}

		time.Sleep(osdKillPollInterval)
	}
}

func (m *OSDManager) waitForOSDPresence(osd int64, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		present, err := m.haveOSDInCeph(osd)
		if err != nil {
			return false, err
		}
		if present {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		time.Sleep(osdPresencePollInterval)
	}
}

// killOSD terminates the osd process for an osd.id.
func (m *OSDManager) killOSD(osd int64) error {
	cmdline := fmt.Sprintf("ceph-osd .* --id %d$", osd)
	_, err := m.runner.RunCommand("pkill", "-f", cmdline)
	if err != nil {
		if isExitCode(err, 1) {
			logger.Infof("osd.%d process is already stopped", osd)
			return nil
		}
		logger.Errorf("Failed to kill osd.%d: %v", osd, err)
		return fmt.Errorf("failed to kill osd.%d: %w", osd, err)
	}

	exited, err := m.waitForOSDExit(cmdline, osdKillGracePeriod)
	if err != nil {
		return err
	}
	if exited {
		return nil
	}

	logger.Warnf("osd.%d did not exit after SIGTERM, sending SIGKILL", osd)
	_, err = m.runner.RunCommand("pkill", "-9", "-f", cmdline)
	if err != nil {
		logger.Errorf("Failed to force kill osd.%d: %v", osd, err)
		return fmt.Errorf("failed to force kill osd.%d: %w", osd, err)
	}

	exited, err = m.waitForOSDExit(cmdline, osdKillForceGracePeriod)
	if err != nil {
		return err
	}
	if !exited {
		return fmt.Errorf("timed out waiting for osd.%d to exit after SIGKILL", osd)
	}

	return nil
}

// SetReplicationFactor sets the size of the given pools, or of every existing
// pool when pools is ["*"]. When setDefault is true it also sets the default
// size of pools created later.
func SetReplicationFactor(pools []string, size int64, setDefault bool) error {
	ssize := fmt.Sprintf("%d", size)
	if setDefault {
		_, err := common.ProcessExec.RunCommand("ceph", "config", "set", "global",
			"osd_pool_default_size", ssize)
		if err != nil {
			return fmt.Errorf("failed to set pool size default: %w", err)
		}

		allowSizeOne := "true"
		if size != 1 {
			allowSizeOne = "false"
		}

		_, err = common.ProcessExec.RunCommand("ceph", "config", "set", "global",
			"mon_allow_pool_size_one", allowSizeOne)
		if err != nil {
			return fmt.Errorf("failed to set size one pool config option: %w", err)
		}
	} else if size == 1 {
		// Ceph refuses a pool size of one unless mon_allow_pool_size_one is
		// set. It is only ever enabled here: other pools, or the default,
		// may still rely on it, so a larger size must not switch it off.
		_, err := common.ProcessExec.RunCommand("ceph", "config", "set", "global",
			"mon_allow_pool_size_one", "true")
		if err != nil {
			return fmt.Errorf("failed to set size one pool config option: %w", err)
		}
	}

	if len(pools) == 1 && pools[0] == "*" {
		// Apply setting to all existing pools.
		out, err := common.ProcessExec.RunCommand("ceph", "osd", "pool", "ls", "--format", "json")
		if err != nil {
			return fmt.Errorf("failed to list pools: %w", err)
		}

		err = json.Unmarshal([]byte(out), &pools)
		if err != nil {
			return fmt.Errorf("Failed to parse OSD pool names: %w", err)
		}
	}

	for _, pool := range pools {
		pool = strings.TrimSpace(pool)
		if pool == "" {
			continue
		}

		_, err := common.ProcessExec.RunCommand("ceph", "osd", "pool", "set", pool, "size", ssize, "--yes-i-really-mean-it")
		if err != nil {
			return fmt.Errorf("failed to set pool size for %s: %w", pool, err)
		}
	}

	return nil
}

// WaitForOSDsReady polls until enough OSDs are up to satisfy pool replication
// requirements. The required count is max(pool.Size) across all pools, falling
// back to osd_pool_default_size if no pools exist.
func WaitForOSDsReady(ctx context.Context) error {
	for {
		required, err := getRequiredOSDCount(ctx)
		if err != nil {
			logger.Debugf("Failed to determine required OSD count: %v", err)
		} else {
			count, err := getUpOSDCount(ctx)
			if err == nil && count >= required {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for OSDs to be ready: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// getRequiredOSDCount returns the maximum pool size across all pools, or the
// default pool size if no pools exist.
func getRequiredOSDCount(ctx context.Context) (int64, error) {
	pools, err := GetOSDPools(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get pools: %w", err)
	}

	if len(pools) == 0 {
		return getDefaultPoolSize(ctx)
	}

	var maxSize int64
	for _, pool := range pools {
		if pool.Size > maxSize {
			maxSize = pool.Size
		}
	}

	return maxSize, nil
}

// getDefaultPoolSize reads the osd_pool_default_size configuration value.
func getDefaultPoolSize(ctx context.Context) (int64, error) {
	output, err := cephRunContext(ctx, "config", "get", "mon", "osd_pool_default_size")
	if err != nil {
		return 0, fmt.Errorf("failed to get osd_pool_default_size: %w", err)
	}

	size, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse osd_pool_default_size %q: %w", output, err)
	}

	return size, nil
}

// getUpOSDCount returns the number of OSDs currently in the up state.
func getUpOSDCount(ctx context.Context) (int64, error) {
	output, err := cephRunContext(ctx, "osd", "dump", "-f", "json-pretty")
	if err != nil {
		return 0, fmt.Errorf("failed to get OSD dump: %w", err)
	}

	upOsds := gjson.Get(output, "osds.#(up==1)#.uuid") // select all uuids where the up field equals 1
	return int64(len(upOsds.Array())), nil
}

// GetOSDPools returns a list of OSD Pools and their configurations.
func GetOSDPools(ctx context.Context) ([]types.Pool, error) {
	out, err := cephRunContext(ctx, "osd", "pool", "ls", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("failed to list pools: %w", err)
	}

	var poolNames []string
	err = json.Unmarshal([]byte(out), &poolNames)
	if err != nil {
		return nil, fmt.Errorf("Failed to parse OSD pool names: %w", err)
	}

	pools := make([]types.Pool, 0, len(poolNames))
	for _, name := range poolNames {
		out, err := cephRunContext(ctx, "osd", "pool", "get", name, "all", "--format", "json")
		if err != nil {
			return nil, fmt.Errorf("Failed to fetch configuration for OSD pool %q: %w", name, err)
		}

		var pool types.Pool
		err = json.Unmarshal([]byte(out), &pool)
		if err != nil {
			return nil, fmt.Errorf("Failed to parse %q OSD pool configuration: %w", name, err)
		}

		pools = append(pools, pool)
	}

	return pools, nil
}

// CephPool abstracts the paramters of a ceph pool as provided by `osd pool ls detail`
type CephPool struct {
	Id          int                    `json:"pool_id" yaml:"pool_id"`
	Name        string                 `json:"pool_name" yaml:"pool_name"`
	Application map[string]interface{} `json:"application_metadata" yaml:"application_metadata"`
}

// ListPools lists the current pools on the ceph cluster,
// Additionally filtered for requested application name.
func ListPools(application string) []CephPool {
	args := []string{"osd", "pool", "ls", "detail", "--format", "json"}

	output, err := common.ProcessExec.RunCommand("ceph", args...)
	if err != nil {
		return []CephPool{}
	}

	logger.Infof("OSD: Pool list %s", output)

	ret := []CephPool{}
	err = json.Unmarshal([]byte(output), &ret)
	if err != nil {
		logger.Warnf("Failed to Unmarshal pool details: %v", err)
		return []CephPool{}
	}

	// if no application filter provided.
	if len(application) == 0 {
		return ret
	}

	// filtered return slice of maximum needed size.
	filterdRet := make([]CephPool, len(ret))
	counter := 0
	for _, cephPool := range ret {
		_, ok := cephPool.Application[application]
		if ok {
			// append to the filter slice.
			logger.Infof("OSD: Found match(%s) for application(%s)", cephPool.Name, application)
			filterdRet[counter] = cephPool
			counter++
		}
	}

	logger.Infof("OSD: Filtered Pool list %v", filterdRet)
	return filterdRet
}

// SetOsdState start or stop OSD service
func SetOsdState(up bool) error {
	var err error

	switch up {
	case true:
		err = snapStart("osd", true)
	case false:
		err = snapStop("osd", true)
	}

	if err != nil {
		return fmt.Errorf("failed to change the state of osd service: %w", err)
	}
	return nil
}
