package common

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"

	"github.com/canonical/microceph/microceph/api/types"
	"github.com/canonical/microceph/microceph/constants"
	"github.com/canonical/microceph/microceph/logger"
)

// IsMounted checks if a device is mounted.
func IsMounted(device string) (bool, error) {
	return IsMountedWithFs(device, afero.NewOsFs())
}

// IsMountedWithFs checks if a device is mounted using the provided filesystem.
func IsMountedWithFs(device string, fs afero.Fs) (bool, error) {
	// Resolve any symlink and get the absolute path of the device.
	resolvedPath, err := filepath.EvalSymlinks(filepath.Join(constants.GetPathConst().RootFs, device))
	if err != nil {
		// Handle errors other than not existing differently as EvalSymlinks takes care of symlink resolution
		return false, err
	}

	// Use findmnt to check if the device is mounted, more reliable than checking /proc/mounts directly.
	// findmnt --source returns 0 if the device is mounted, 1 if not
	_, err = ProcessExec.RunCommand("findmnt", "--source", resolvedPath)
	if err != nil {
		// Try to unwrap and check the original error
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			if exitError.ExitCode() == 1 {
				// Exit code 1 means device not found/not mounted
				return false, nil
			}
		}
		// Other errors (command not found, permission issues, etc.)
		return false, err
	}

	// Exit code 0 means device is mounted
	return true, nil
}

// OSDDeviceLink describes one OSD data or auxiliary device symlink inside an OSD data dir.
type OSDDeviceLink struct {
	Name      string
	Auxiliary bool
}

// CephOSDDeviceLinks returns the symlink names MicroCeph uses to track raw and encrypted OSD devices.
func CephOSDDeviceLinks() []OSDDeviceLink {
	return []OSDDeviceLink{
		{Name: "block", Auxiliary: false},
		{Name: "block.wal", Auxiliary: true},
		{Name: "block.db", Auxiliary: true},
		{Name: "unencrypted", Auxiliary: false},
		{Name: "unencrypted.wal", Auxiliary: true},
		{Name: "unencrypted.db", Auxiliary: true},
	}
}

// IsCephDevice checks if a given device is used as either a WAL or DB block device in any Ceph OSD.
func IsCephDevice(device string) (bool, error) {
	return IsCephDeviceWithFs(device, afero.NewOsFs())
}

// IsCephDeviceWithFs checks if a given device is used as either a WAL or DB block device in any Ceph OSD using the provided filesystem.
func IsCephDeviceWithFs(device string, fs afero.Fs) (bool, error) {
	// Resolve the given device path first to handle any symlinks
	resolved, err := filepath.EvalSymlinks(device)
	if err != nil {
		logger.Errorf("failed to resolve device path: %v", err)
		return false, err
	}
	// Check all ceph data dirs
	baseDir := filepath.Join(constants.GetPathConst().DataPath, "osd")
	osdDirs, err := afero.ReadDir(fs, baseDir)
	if err != nil {
		// Likely no OSDs exist yet
		logger.Debugf("couldn't read osd data dir %s: %v", baseDir, err)
		return false, nil
	}
	// Do we have a block{,.wal,.db} or unencrypted{,.wal,.db} symlink pointing to the given
	// device? If yes it's already being used as a ceph device.
	for _, osdDir := range osdDirs {
		if osdDir.IsDir() {
			if !strings.HasPrefix(osdDir.Name(), "ceph-") {
				continue
			}
			for _, link := range CephOSDDeviceLinks() {
				symlinkPath := filepath.Join(baseDir, osdDir.Name(), link.Name)
				resolvedPath, err := filepath.EvalSymlinks(symlinkPath)
				if err == nil {
					if resolvedPath == resolved {
						logger.Debugf("device %s is used as %s for OSD %s", device, link.Name, osdDir.Name())
						return true, nil
					}
				} else if !os.IsNotExist(err) {
					logger.Errorf("failed to resolve symlink %s: %v", symlinkPath, err)
					return false, err
				}
			}
		}
	}
	// Fall-through: no symlink found
	logger.Debugf("device %s is not used as WAL or DB device for any OSD", device)
	return false, nil
}

// IsPristineDisk checks for existing data or storage signatures. LUKS mappings
// use signature checks instead of zero-byte checks: untouched encrypted sectors
// do not decrypt to zero plaintext.
func IsPristineDisk(devicePath string) (bool, error) {
	return IsPristineDiskWithFs(devicePath, afero.NewOsFs())
}

// IsPristineDiskWithFs checks if a block device is pristine using the provided filesystem.
func IsPristineDiskWithFs(devicePath string, fs afero.Fs) (bool, error) {
	logger.Infof("Start pristine disk check for device: %s", devicePath)

	luks, err := isLUKSMapping(devicePath, fs)
	if err != nil {
		return false, err
	}
	if luks {
		pristine, err := checkDeviceSignatures(devicePath)
		if err != nil || !pristine {
			return false, err
		}
		return checkLUKSDeviceLabels(devicePath)
	}

	// First, quick check of some likely locations for non-zero data
	logger.Debugf("Perform zero-byte check on device: %s", devicePath)
	pristineByZeroCheck, err := checkForZeros(devicePath, fs)
	if err != nil {
		logger.Errorf("Zero-byte check failed for device %s: %v", devicePath, err)
		return false, err
	}
	if !pristineByZeroCheck {
		logger.Infof("Device %s failed zero-byte check - contains non-zero data at strategic locations", devicePath)
		return false, nil
	}

	// Second, use ceph-bluestore-tool to check for any labels
	logger.Debugf("Performing ceph-bluestore-tool label check on device: %s", devicePath)
	pristineByCephTool, err := checkDeviceWithBluestoreTool(devicePath)
	if err != nil {
		// If ceph-bluestore-tool fails for any reason, treat as pristine for robustness
		logger.Infof("ceph-bluestore-tool check failed for %s, treating as pristine for robustness: %v", devicePath, err)
		return true, nil
	}

	logger.Infof("Device %s pristine", devicePath)
	return pristineByCephTool, nil
}

var luksMappingUUID = regexp.MustCompile(`^CRYPT-LUKS[12]-[[:xdigit:]]{32}-.+$`)

// isLUKSMapping uses kernel metadata, not a caller-controlled device path or
// mapper name. Other device-mapper targets retain ordinary pristine checks.
func isLUKSMapping(devicePath string, fs afero.Fs) (bool, error) {
	info, err := fs.Stat(devicePath)
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		return false, nil
	}
	deviceStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, fmt.Errorf("cannot inspect device number for %s", devicePath)
	}
	path := fmt.Sprintf("/sys/dev/block/%d:%d/dm/uuid", unix.Major(deviceStat.Rdev), unix.Minor(deviceStat.Rdev))
	uuid, err := afero.ReadFile(fs, path)
	if os.IsNotExist(err) {
		return false, nil // A block device that is not a device-mapper target.
	}
	if err != nil {
		return false, fmt.Errorf("cannot inspect mapper UUID for %s: %w", devicePath, err)
	}
	return luksMappingUUID.MatchString(strings.TrimSpace(string(uuid))), nil
}

// checkDeviceSignatures probes without erasing anything. In particular this
// rejects filesystem, partition-table, nested LUKS and BlueStore signatures.
// Probe failures or malformed output must never authorize device enrollment.
func checkDeviceSignatures(devicePath string) (bool, error) {
	output, err := ProcessExec.RunCommand("wipefs", "--no-act", "--json", devicePath)
	if err != nil {
		return false, fmt.Errorf("cannot inspect storage signatures on %s: %w", devicePath, err)
	}
	var result map[string]json.RawMessage
	err = json.Unmarshal([]byte(output), &result)
	if err != nil {
		return false, fmt.Errorf("invalid signature probe output for %s: %w", devicePath, err)
	}
	raw, ok := result["signatures"]
	if !ok {
		return false, fmt.Errorf("signature probe output for %s has no signatures field", devicePath)
	}
	var signatures []json.RawMessage
	err = json.Unmarshal(raw, &signatures)
	if err != nil {
		return false, fmt.Errorf("invalid signatures for %s: %w", devicePath, err)
	}
	return len(signatures) == 0, nil
}

// checkLUKSDeviceLabels retains BlueStore's secondary-label checks without the
// legacy raw-disk check's assumption that any tool failure means no labels.
func checkLUKSDeviceLabels(devicePath string) (bool, error) {
	output, err := ProcessExec.RunCommand("ceph-bluestore-tool", "show-label", "--dev", devicePath)
	if err == nil {
		return false, nil // At least one existing BlueStore label was found.
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 1 {
		return false, fmt.Errorf("cannot inspect BlueStore labels on %s: %w", devicePath, err)
	}
	// Require no-label diagnostics: exit 1 and empty JSON also occur on probe failures.
	var runError shared.RunError
	if !errors.As(err, &runError) || runError.StdErr() == nil {
		return false, fmt.Errorf("missing BlueStore probe diagnostics for %s: %w", devicePath, err)
	}
	diagnostics := strings.Split(strings.TrimSpace(runError.StdErr().String()), "\n")
	if len(diagnostics) != 2 ||
		!strings.HasSuffix(diagnostics[0], " -1 bluestore("+devicePath+") No valid bdev label found") ||
		diagnostics[1] != "unable to read label for "+devicePath+": (2) No such file or directory" {
		return false, fmt.Errorf("cannot establish absence of BlueStore labels on %s: %w", devicePath, err)
	}
	// With no labels, show-label exits 1 and emits {"<device>": {}}.
	// A missing executable, invalid JSON or missing device result must not
	// silently authorize enrollment of a mapping whose contents are non-zero.
	var labels map[string]map[string]json.RawMessage
	decodeErr := json.Unmarshal([]byte(output), &labels)
	if decodeErr != nil {
		return false, fmt.Errorf("invalid BlueStore probe output for %s: %w", devicePath, decodeErr)
	}
	deviceLabels, ok := labels[devicePath]
	if !ok || deviceLabels == nil {
		return false, fmt.Errorf("BlueStore probe output has no device result for %s", devicePath)
	}
	return len(deviceLabels) == 0, nil
}

// checkForZeros performs lightweight zero-byte checking on some strategic locations of the device
// in 512b chunks
func checkForZeros(devicePath string, fs afero.Fs) (bool, error) {
	file, err := fs.Open(devicePath)
	if err != nil {
		logger.Errorf("failed to open device %s: %v", devicePath, err)
		return false, err
	}
	defer file.Close()

	deviceSize, err := getBlockDeviceSize(devicePath)
	if err != nil {
		logger.Errorf("failed to get block device size for %s: %v", devicePath, err)
		return false, err
	}
	logger.Debugf("Device %s size: %d bytes", devicePath, deviceSize)

	// Define locations to check (in bytes from start)
	checkPoints := []int64{
		0,       // Beginning of disk (MBR, GPT primary)
		512,     // and second sector
		1024,    // Superblock
		2048,    // GPT backup
		4096,    // Filesystem superblock
		65536,   // 64KB
		1048576, // 1MB
	}

	// Add some locations at the end of the disk
	if deviceSize > 1048576 {
		checkPoints = append(checkPoints, deviceSize-1024, deviceSize-512)
		logger.Debugf("Device %s is large enough, add end-of-disk checkpoints", devicePath)
	}

	const checkSize = 512
	buffer := make([]byte, checkSize)

	for i, offset := range checkPoints {
		if offset < 0 || offset+checkSize > deviceSize {
			logger.Debugf("Skipping checkpoint %d at offset %d (out of bounds for %s)", i+1, offset, devicePath)
			continue
		}

		logger.Debugf("Checking %d/%d at offset %d on device %s", i+1, len(checkPoints), offset, devicePath)

		_, err := file.Seek(offset, 0)
		if err != nil {
			logger.Errorf("failed to seek to %d in device %s: %v", offset, devicePath, err)
			return false, err
		}

		bytesRead, err := file.Read(buffer)
		if err != nil {
			logger.Errorf("failed to read from device %s at %d: %v", devicePath, offset, err)
			return false, err
		}

		for j := 0; j < bytesRead; j++ {
			if buffer[j] != 0x0 {
				logger.Infof("Device %s has non-zero data at offset %d (byte %d: 0x%02x), not pristine", devicePath, offset, j, buffer[j])
				return false, nil
			}
		}
		logger.Debugf("Checkpoint %d/%d at %d passed (all zeros)", i+1, len(checkPoints), offset)
	}

	logger.Debugf("All %d checkpoints passed for device %s", len(checkPoints), devicePath)
	return true, nil
}

// getBlockDeviceSize returns the size of a block device in bytes.
// It reads from sysfs; for regular files (used in tests), it falls back to stat.Size().
func getBlockDeviceSize(devicePath string) (int64, error) {
	// First resolve symlinks to get the real device path
	resolved, err := filepath.EvalSymlinks(devicePath)
	if err != nil {
		return 0, fmt.Errorf("failed to resolve device path: %w", err)
	}

	// Stat the device to get mode and device numbers
	info, err := os.Stat(resolved)
	if err != nil {
		return 0, fmt.Errorf("failed to stat device: %w", err)
	}

	// Check if this is a block device
	if info.Mode()&os.ModeDevice != 0 {
		// Get the underlying syscall.Stat_t to access device major/minor
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok {
			// Use /sys/dev/block/<major>:<minor>/size which works for all block devices
			// including those created with mknod (custom device node names).
			major := unix.Major(stat.Rdev)
			minor := unix.Minor(stat.Rdev)
			sysfsPath := fmt.Sprintf("/sys/dev/block/%d:%d/size", major, minor)

			if data, err := os.ReadFile(sysfsPath); err == nil {
				sectors, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
				if err != nil {
					return 0, fmt.Errorf("failed to parse device size from sysfs: %w", err)
				}
				// Convert sectors (512 bytes each) to bytes
				return sectors * 512, nil
			}
		}
		// Block device but couldn't get size from sysfs
		return 0, fmt.Errorf("unable to determine block device size from sysfs")
	}

	// Regular file - use stat.Size() (used in unit tests)
	if info.Size() == 0 {
		return 0, fmt.Errorf("unable to determine device size (stat returned 0)")
	}
	return info.Size(), nil
}

// checkDeviceWithBluestoreTool uses ceph-bluestore-tool to check for existing labels
func checkDeviceWithBluestoreTool(devicePath string) (bool, error) {
	logger.Debugf("Running ceph-bluestore-tool show-label on device: %s", devicePath)

	output, err := ProcessExec.RunCommand("ceph-bluestore-tool", "show-label", "--dev", devicePath)
	if err != nil {
		// Treat all errors as "device is pristine" for this includes "no label found"
		logger.Infof("ceph-bluestore-tool check on %s returned error, likely pristine: %v", devicePath, err)
		logger.Debugf("ceph-bluestore-tool output for %s: %s", devicePath, output)
		return true, nil
	}

	// show-label succeeds --> there's an existing bluestore label
	logger.Infof("ceph-bluestore-tool found existing bluestore labels on %s (not pristine)", devicePath)
	logger.Debugf("ceph-bluestore-tool output for %s: %s", devicePath, output)
	return false, nil
}

// GetDevicePath computes the stable device path for a storage disk.
// It prefers DeviceID (by-id), falls back to DevicePath (by-path), then ID (/dev/X).
func GetDevicePath(disk *api.ResourcesStorageDisk) string {
	if len(disk.DeviceID) > 0 {
		return fmt.Sprintf("%s%s", constants.DevicePathPrefix, disk.DeviceID)
	}
	if len(disk.DevicePath) > 0 {
		return fmt.Sprintf("/dev/disk/by-path/%s", disk.DevicePath)
	}
	return fmt.Sprintf("/dev/%s", disk.ID)
}

// DiskFilterConfig holds configuration for disk filtering operations.
type DiskFilterConfig struct {
	// IsMountedFunc checks if a device path is mounted.
	// If nil, defaults to IsMounted.
	IsMountedFunc func(string) (bool, error)

	// IsCephDeviceFunc checks if a device is used as a Ceph WAL/DB device.
	// If nil, defaults to IsCephDevice.
	IsCephDeviceFunc func(string) (bool, error)

	// IsHeldFunc checks if a disk, given by its kernel name, is held by
	// another block device. If nil, defaults to IsHeld.
	IsHeldFunc func(string) (bool, error)
}

// IsHeld checks if the disk with the given kernel name (e.g. "sdb") is held by
// another block device.
func IsHeld(name string) (bool, error) {
	return IsHeldWithFs(name, afero.NewOsFs())
}

// IsHeldWithFs checks if the disk with the given kernel name is held by another
// block device using the provided filesystem.
//
// The kernel lists in /sys/class/block/<name>/holders every device that has
// claimed the disk exclusively, such as a device-mapper multipath map, an LVM
// logical volume or an md array. A held disk cannot be opened exclusively, so
// creating an OSD on it fails with "Device or resource busy". Each path of a
// multipath LUN is held this way by its mpath map.
func IsHeldWithFs(name string, fs afero.Fs) (bool, error) {
	holdersDir := filepath.Join(constants.GetPathConst().RootFs, "sys", "class", "block", name, "holders")
	holders, err := afero.ReadDir(fs, holdersDir)
	if err != nil {
		// Kernels expose holders for every block device; a missing directory
		// means nothing claims the disk.
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}

	return len(holders) > 0, nil
}

// FilterAvailableDisks filters storage disks to find those available for OSD creation.
// memberName is the cluster member name of this node, which is what configured
// disks record as their location.
// It excludes disks that:
// - Have partitions
// - Are smaller than MinOSDSize (2GB)
// - Are already configured as OSDs
// - Are currently mounted
// - Are used as Ceph WAL/DB devices
// - Are held by another block device (e.g. multipath, LVM or md members)
func FilterAvailableDisks(storage *api.ResourcesStorage, configuredDisks types.Disks, memberName string, cfg *DiskFilterConfig) ([]api.ResourcesStorageDisk, error) {
	// Set defaults for nil functions
	isMounted := IsMounted
	isCephDevice := IsCephDevice
	isHeld := IsHeld
	if cfg != nil {
		if cfg.IsMountedFunc != nil {
			isMounted = cfg.IsMountedFunc
		}
		if cfg.IsCephDeviceFunc != nil {
			isCephDevice = cfg.IsCephDeviceFunc
		}
		if cfg.IsHeldFunc != nil {
			isHeld = cfg.IsHeldFunc
		}
	}

	var available []api.ResourcesStorageDisk

	for _, disk := range storage.Disks {
		logger.Debugf("FilterAvailableDisks: checking disk %s, size %d, type %s", disk.ID, disk.Size, disk.Type)

		// Skip read-only disks.
		if disk.ReadOnly {
			logger.Infof("FilterAvailableDisks: ignoring device %s, it is read-only", disk.ID)
			continue
		}

		// Skip disks with partitions
		if len(disk.Partitions) > 0 {
			logger.Infof("FilterAvailableDisks: ignoring device %s, it has partitions", disk.ID)
			continue
		}

		// Minimum size check (2GB)
		if disk.Size < constants.MinOSDSize {
			logger.Infof("FilterAvailableDisks: ignoring device %s, size less than 2GB", disk.ID)
			continue
		}

		devicePath := GetDevicePath(&disk)

		// Check if already configured as OSD on this host. Match on the
		// member name rather than the hostname: they differ when a custom
		// name was chosen at init or the host was renamed after joining.
		found := false
		for _, configured := range configuredDisks {
			if configured.Location != memberName {
				continue
			}
			if configured.Path == devicePath {
				found = true
				break
			}
		}
		if found {
			logger.Infof("FilterAvailableDisks: ignoring device %s, already configured as OSD", disk.ID)
			continue
		}

		// Check if mounted
		mounted, err := isMounted(devicePath)
		if err != nil {
			logger.Errorf("FilterAvailableDisks: error checking if device %s is mounted: %v", devicePath, err)
			continue
		}
		if mounted {
			logger.Infof("FilterAvailableDisks: ignoring device %s, it is mounted", disk.ID)
			continue
		}

		// Check if used as Ceph WAL/DB device
		isCephDev, err := isCephDevice(devicePath)
		if err != nil {
			logger.Errorf("FilterAvailableDisks: error checking if device %s is ceph device: %v", devicePath, err)
			continue
		}
		if isCephDev {
			logger.Infof("FilterAvailableDisks: ignoring device %s, it is a Ceph device", disk.ID)
			continue
		}

		// Check if held by another block device, e.g. a path of a multipath LUN.
		held, err := isHeld(disk.ID)
		if err != nil {
			logger.Errorf("FilterAvailableDisks: error checking if device %s is held: %v", disk.ID, err)
			continue
		}
		if held {
			logger.Infof("FilterAvailableDisks: ignoring device %s, it is held by another block device", disk.ID)
			continue
		}

		available = append(available, disk)
	}

	return available, nil
}
