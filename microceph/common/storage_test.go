package common

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/microceph/microceph/api/types"
	"github.com/canonical/microceph/microceph/constants"
	"github.com/canonical/microceph/microceph/tests"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// MockRunner implements the Runner interface for testing
type MockRunner struct {
	mock.Mock
}

func (m *MockRunner) RunCommand(name string, arg ...string) (string, error) {
	args := m.Called(append([]interface{}{name}, interfaceSlice(arg)...)...)
	return args.String(0), args.Error(1)
}

func (m *MockRunner) RunCommandContext(ctx context.Context, name string, arg ...string) (string, error) {
	args := m.Called(append([]interface{}{ctx, name}, interfaceSlice(arg)...)...)
	return args.String(0), args.Error(1)
}

// Helper function to convert []string to []interface{}
func interfaceSlice(slice []string) []interface{} {
	result := make([]interface{}, len(slice))
	for i, v := range slice {
		result[i] = v
	}
	return result
}

// createRealExitError creates a real exec.ExitError by running a command that fails
func createRealExitError(code int) error {
	var cmd *exec.Cmd
	if code == 1 {
		// Use 'false' command which always exits with code 1
		cmd = exec.Command("false")
	} else {
		// For other exit codes, use 'sh -c "exit N"'
		cmd = exec.Command("sh", "-c", "exit "+string(rune(code+'0')))
	}

	err := cmd.Run()
	// This will be a real *exec.ExitError with the correct exit code
	return err
}

func NewMockExitError(code int) error {
	return createRealExitError(code)
}

type StorageDeviceTestSuite struct {
	tests.BaseSuite
	devicePath string
}

func (s *StorageDeviceTestSuite) SetupTest() {
	s.BaseSuite.SetupTest()
	s.CopyCephConfigs()

	osdDir := filepath.Join(s.Tmp, "SNAP_COMMON", "data", "osd", "ceph-0")
	_ = os.MkdirAll(osdDir, 0775)
	// create a temp file to use as a device
	s.devicePath = filepath.Join(s.Tmp, "device")
	_, _ = os.Create(s.devicePath)
	_ = os.MkdirAll(filepath.Join(s.Tmp, "dev"), 0775)
	_, _ = os.Create(filepath.Join(s.Tmp, "dev", "sdb"))
	_, _ = os.Create(filepath.Join(s.Tmp, "dev", "sdc"))
}

func (s *StorageDeviceTestSuite) TestIsCephDeviceNotADevice() {
	isCeph, err := IsCephDevice(s.devicePath)
	s.NoError(err, "There should not be an error when checking a device that is not used by Ceph")
	s.False(isCeph, "The device should not be identified as a Ceph device")
}

func (s *StorageDeviceTestSuite) TestIsCephDeviceHaveDevice() {
	// create a symlink to the device file
	_ = os.Symlink(s.devicePath, filepath.Join(s.Tmp, "SNAP_COMMON", "data", "osd", "ceph-0", "block"))
	isCeph, err := IsCephDevice(s.devicePath)
	s.NoError(err, "There should not be an error when checking a device that is used by Ceph")
	s.True(isCeph, "The device should be identified as a Ceph device")
}

func (s *StorageDeviceTestSuite) TestIsCephDeviceHaveEncryptedAuxDevice() {
	err := os.Symlink(s.devicePath, filepath.Join(s.Tmp, "SNAP_COMMON", "data", "osd", "ceph-0", "unencrypted.wal"))
	s.NoError(err)
	isCeph, err := IsCephDevice(s.devicePath)
	s.NoError(err, "There should not be an error when checking a raw aux device tracked through unencrypted.wal")
	s.True(isCeph, "The raw aux device should be identified as a Ceph device")
}

func (s *StorageDeviceTestSuite) TestIsMounted() {
	// Test with a device that doesn't exist in the real filesystem
	// This should return an error from EvalSymlinks since the path doesn't exist
	mounted, err := IsMounted("/dev/nonexistent")
	s.Error(err, "There should be an error when checking a non-existent device")
	s.False(mounted, "A non-existent device should not be mounted")

	// Second test, need to mock ProcessExec to avoid calling the real findmnt
	originalProcessExec := ProcessExec
	defer func() { ProcessExec = originalProcessExec }()
	mockRunner := &MockRunner{}
	ProcessExec = mockRunner

	// Mock findmnt to return exit status 1 (device not mounted) using real exec.ExitError
	exitError1 := createRealExitError(1)
	mockRunner.On("RunCommand", "findmnt", "--source", mock.AnythingOfType("string")).Return("", exitError1).Once()

	devicePath := "/dev/sdb" // We have a dummy device path for testing
	mounted, err = IsMounted(devicePath)
	// Should handle exit code 1 as "not mounted" without error
	s.NoError(err, "There should not be an error when findmnt returns 'not mounted'")
	s.False(mounted, "Device should not be mounted in test environment")

	// Test device that is mounted (exit code 0)
	mockRunner.On("RunCommand", "findmnt", "--source", mock.AnythingOfType("string")).Return("", nil).Once()
	mounted, err = IsMounted(devicePath)
	s.NoError(err, "There should not be an error when findmnt returns 'mounted'")
	s.True(mounted, "Device should be mounted when findmnt returns exit code 0")
}

func TestStorageDeviceSuite(t *testing.T) {
	suite.Run(t, new(StorageDeviceTestSuite))
}

// TestIsPristineDisk tests the pristine disk check
func (s *StorageDeviceTestSuite) TestIsPristineDisk() {
	// Create a test device file with some non-zero data
	devicePath := filepath.Join(s.Tmp, "test-device")

	// Create a device with non-zero data at the beginning
	data := make([]byte, 4096)
	data[100] = 0xFF // Add non-zero byte
	err := os.WriteFile(devicePath, data, 0644)
	s.NoError(err)

	// Test with real filesystem
	fs := afero.NewOsFs()

	// Mock ProcessExec to avoid calling real ceph-bluestore-tool
	// Note: getBlockDeviceSize uses sysfs for block devices but falls back to stat.Size()
	// for regular files (like our test files), so no mock needed for size detection.
	originalProcessExec := ProcessExec
	defer func() { ProcessExec = originalProcessExec }()
	mockRunner := &MockRunner{}
	ProcessExec = mockRunner

	// Mock ceph-bluestore-tool to return error (no labels found)
	mockRunner.On("RunCommand", "ceph-bluestore-tool", "show-label", "--dev", devicePath).Return("", NewMockExitError(2)).Once()

	// Should detect non-pristine due to non-zero data
	isPristine, err := IsPristineDiskWithFs(devicePath, fs)
	s.NoError(err)
	s.False(isPristine, "Device with non-zero data should not be pristine")

	// Test with all-zero device
	zeroData := make([]byte, 2*1024*1024) // Make it large enough for all checkpoints
	err = os.WriteFile(devicePath, zeroData, 0644)
	s.NoError(err)

	// Mock ceph-bluestore-tool to return error (no labels found)
	mockRunner.On("RunCommand", "ceph-bluestore-tool", "show-label", "--dev", devicePath).Return("", NewMockExitError(2)).Once()

	// Should be pristine (all zeros and no labels)
	isPristine, err = IsPristineDiskWithFs(devicePath, fs)
	s.NoError(err)
	s.True(isPristine, "Device with all zeros and no labels should be pristine")

	// Test with labels found - create new zero device for this test
	labelDevicePath := filepath.Join(s.Tmp, "test-device-with-labels")
	err = os.WriteFile(labelDevicePath, zeroData, 0644)
	s.NoError(err)

	// Mock ceph-bluestore-tool to return success (labels found)
	mockRunner.On("RunCommand", "ceph-bluestore-tool", "show-label", "--dev", labelDevicePath).Return("label data", nil).Once()

	// Should not be pristine due to existing labels
	isPristine, err = IsPristineDiskWithFs(labelDevicePath, fs)
	s.NoError(err)
	s.False(isPristine, "Device with existing labels should not be pristine")
}

func TestFilterAvailableDisksExcludesReadOnly(t *testing.T) {
	storage := &api.ResourcesStorage{
		Disks: []api.ResourcesStorageDisk{
			{
				ID:         "vda",
				DevicePath: "virtio-pci-0000:06:00.0",
				Size:       8 * 1024 * 1024 * 1024,
				Type:       "virtio",
				ReadOnly:   true,
				Partitions: []api.ResourcesStorageDiskPartition{},
			},
			{
				ID:         "vdb",
				DevicePath: "virtio-pci-0000:07:00.0",
				Size:       8 * 1024 * 1024 * 1024,
				Type:       "virtio",
				ReadOnly:   false,
				Partitions: []api.ResourcesStorageDiskPartition{},
			},
		},
	}

	available, err := FilterAvailableDisks(storage, types.Disks{}, "node-a", &DiskFilterConfig{
		IsMountedFunc:    func(string) (bool, error) { return false, nil },
		IsCephDeviceFunc: func(string) (bool, error) { return false, nil },
		IsHeldFunc:       func(string) (bool, error) { return false, nil },
	})
	require.NoError(t, err)
	require.Len(t, available, 1)
	assert.Equal(t, "vdb", available[0].ID)
}

func TestFilterAvailableDisksExcludesDisksConfiguredOnLocalMember(t *testing.T) {
	hostname, err := os.Hostname()
	require.NoError(t, err)

	// The member name deliberately differs from the hostname, as it does
	// when a custom name was chosen at init or the host was renamed.
	memberName := hostname + "-member"

	storage := &api.ResourcesStorage{
		Disks: []api.ResourcesStorageDisk{
			{ID: "vda", DevicePath: "virtio-pci-0000:06:00.0", Size: 8 * 1024 * 1024 * 1024, Type: "virtio"},
			{ID: "vdb", DevicePath: "virtio-pci-0000:07:00.0", Size: 8 * 1024 * 1024 * 1024, Type: "virtio"},
			{ID: "vdc", DevicePath: "virtio-pci-0000:08:00.0", Size: 8 * 1024 * 1024 * 1024, Type: "virtio"},
		},
	}
	configured := types.Disks{
		{OSD: 0, Location: memberName, Path: "/dev/disk/by-path/virtio-pci-0000:06:00.0"},
		{OSD: 1, Location: "other-member", Path: "/dev/disk/by-path/virtio-pci-0000:07:00.0"},
		{OSD: 2, Location: hostname, Path: "/dev/disk/by-path/virtio-pci-0000:08:00.0"},
	}

	available, err := FilterAvailableDisks(storage, configured, memberName, &DiskFilterConfig{
		IsMountedFunc:    func(string) (bool, error) { return false, nil },
		IsCephDeviceFunc: func(string) (bool, error) { return false, nil },
		IsHeldFunc:       func(string) (bool, error) { return false, nil },
	})
	require.NoError(t, err)

	ids := make([]string, 0, len(available))
	for _, disk := range available {
		ids = append(ids, disk.ID)
	}
	// vda backs an OSD on this member. vdb and vdc are recorded under other
	// members, so a matching by-path name on this host is a different disk.
	assert.ElementsMatch(t, []string{"vdb", "vdc"}, ids)
}

func TestIsHeldWithFs(t *testing.T) {
	fs := afero.NewMemMapFs()
	blockDir := filepath.Join(constants.GetPathConst().RootFs, "sys", "class", "block")

	// sdb is one path of a multipath LUN, held by its mpath map dm-0.
	err := fs.MkdirAll(filepath.Join(blockDir, "sdb", "holders", "dm-0"), 0755)
	require.NoError(t, err)
	// sdc has a holders directory but nothing claims it.
	err = fs.MkdirAll(filepath.Join(blockDir, "sdc", "holders"), 0755)
	require.NoError(t, err)

	held, err := IsHeldWithFs("sdb", fs)
	require.NoError(t, err)
	assert.True(t, held, "a disk with a holder should be reported as held")

	held, err = IsHeldWithFs("sdc", fs)
	require.NoError(t, err)
	assert.False(t, held, "a disk with an empty holders directory should not be held")

	held, err = IsHeldWithFs("sdd", fs)
	require.NoError(t, err)
	assert.False(t, held, "a disk without a holders directory should not be held")
}

func TestFilterAvailableDisksExcludesHeld(t *testing.T) {
	storage := &api.ResourcesStorage{
		Disks: []api.ResourcesStorageDisk{
			{
				ID:         "sdb",
				DeviceID:   "scsi-SHITACHI_OPEN-V_411515",
				Size:       8 * 1024 * 1024 * 1024,
				Type:       "scsi",
				Partitions: []api.ResourcesStorageDiskPartition{},
			},
			{
				ID:         "sdc",
				DevicePath: "pci-0000:b1:00.0-fc-0x50060e8008a0bf21-lun-1",
				Size:       8 * 1024 * 1024 * 1024,
				Type:       "scsi",
				Partitions: []api.ResourcesStorageDiskPartition{},
			},
			{
				ID:         "sdd",
				DeviceID:   "scsi-SATA_QEMU_HARDDISK_QM00004",
				Size:       8 * 1024 * 1024 * 1024,
				Type:       "scsi",
				Partitions: []api.ResourcesStorageDiskPartition{},
			},
			{
				ID:         "sde",
				DeviceID:   "scsi-SATA_QEMU_HARDDISK_QM00005",
				Size:       8 * 1024 * 1024 * 1024,
				Type:       "scsi",
				Partitions: []api.ResourcesStorageDiskPartition{},
			},
		},
	}

	var checked []string
	available, err := FilterAvailableDisks(storage, types.Disks{}, "node-a", &DiskFilterConfig{
		IsMountedFunc:    func(string) (bool, error) { return false, nil },
		IsCephDeviceFunc: func(string) (bool, error) { return false, nil },
		IsHeldFunc: func(name string) (bool, error) {
			checked = append(checked, name)
			switch name {
			case "sdb", "sdc":
				// Both paths of the same multipath LUN are held by its mpath map.
				return true, nil
			case "sde":
				return false, os.ErrPermission
			}
			return false, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, available, 1)
	assert.Equal(t, "sdd", available[0].ID)
	// The holder check is keyed by kernel name, not by the stable device path.
	assert.Equal(t, []string{"sdb", "sdc", "sdd", "sde"}, checked)
}
