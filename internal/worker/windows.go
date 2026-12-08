package worker

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/lxc/distrobuilder/v3/shared"
	"github.com/lxc/distrobuilder/v3/windows"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/osinfo"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
	"golang.org/x/sys/unix"

	"github.com/FuturFusion/migration-manager/internal/logger"
	internalUtil "github.com/FuturFusion/migration-manager/internal/util"
	migrationAPI "github.com/FuturFusion/migration-manager/shared/api"
)

type BitLockerState int

const (
	BITLOCKERSTATE_UNKNOWN BitLockerState = iota
	BITLOCKERSTATE_UNENCRYPTED
	BITLOCKERSTATE_ENCRYPTED
	BITLOCKERSTATE_CLEARKEY
)

const (
	bitLockerMountPath       string = "/run/mount/dislocker/"
	driversMountPath         string = "/run/mount/drivers/"
	windowsMainMountPath     string = "/run/mount/win_main/"
	windowsRecoveryMountPath string = "/run/mount/win_recovery/"
)

func init() {
	_ = windows.RegisterTemplateFilters()
}

func isWindowsMainFilesystem(child internalUtil.LSBLKFields, code string) bool {
	list, err := subprocess.RunCommand("ntfsls", "/dev/"+child.Name)
	if err != nil {
		slog.Error("Failed to list NTFS files on partition", slog.String("partition", child.Name), slog.Any("error", err))
		return false
	}

	sc := bufio.NewScanner(strings.NewReader(list))
	var matches int
	for sc.Scan() {
		if sc.Text() == internalUtil.WindowsDirectory(code) || sc.Text() == "Program Files" {
			matches++
		}
	}

	return matches == 2
}

func DetermineWindowsPartitions(code string) (mainParent string, base string, recoveryParent string, recovery string, ok bool, err error) {
	partitions, err := internalUtil.ScanPartitions("")
	if err != nil {
		return "", "", "", "", false, err
	}

	for _, dev := range partitions.BlockDevices {
		if dev.Serial != "incus_root" {
			continue
		}

		for _, child := range dev.Children {
			if child.PartLabel == "Basic data partition" && child.PartTypeName == "Microsoft basic data" && isWindowsMainFilesystem(child, code) {
				base = child.Name
				mainParent = child.PKName
			} else if child.PartTypeName == "Windows recovery environment" || child.PartTypeName == "Hidden NTFS WinRE" {
				recovery = child.Name
				recoveryParent = child.PKName
			}
		}
	}

	if base == "" || mainParent == "" {
		// Fall back to the first unlabeled partition with Windows and Program Files directories.
		idx := slices.IndexFunc(partitions.BlockDevices, func(p internalUtil.LSBLKFields) bool { return p.Serial == "incus_root" })
		if idx >= 0 {
			for _, child := range partitions.BlockDevices[idx].Children {
				if child.PartLabel != "" {
					continue
				}

				if isWindowsMainFilesystem(child, code) {
					base = child.Name
					mainParent = child.PKName
					break
				}
			}
		}

		if base == "" || mainParent == "" {
			b, err := json.Marshal(partitions)
			if err != nil {
				return "", "", "", "", false, err
			}

			return "", "", "", "", false, fmt.Errorf("Could not determine partitions: %v", string(b))
		}
	}

	if recovery == "" || recoveryParent == "" {
		return "/dev/" + mainParent, "/dev/" + base, "", "", false, nil
	}

	return "/dev/" + mainParent, "/dev/" + base, "/dev/" + recoveryParent, "/dev/" + recovery, true, nil
}

func WindowsDetectBitLockerStatus(partition string) (BitLockerState, error) {
	// Regexes to determine the BitLocker status.
	unencryptedRegex := regexp.MustCompile(`\[ERROR\] The signature of the volume \(.+\) doesn't match the BitLocker's ones \(-FVE-FS- or MSWIN4.1\). Abort.`)
	bitLockerEnabledRegex := regexp.MustCompile(`\[INFO\] =====================\[ BitLocker information structure \]=====================`)
	noClearKeyRegex := regexp.MustCompile(`\[INFO\] No clear key found.`)
	clearKeyRegex := regexp.MustCompile(`\[INFO\] =======\[ There's a clear key here \]========`)

	stdout, err := subprocess.RunCommand("dislocker-metadata", "-V", partition)

	// Return the status.
	if unencryptedRegex.Match([]byte(stdout)) {
		return BITLOCKERSTATE_UNENCRYPTED, nil
	}

	if bitLockerEnabledRegex.Match([]byte(stdout)) {
		if noClearKeyRegex.Match([]byte(stdout)) {
			return BITLOCKERSTATE_ENCRYPTED, nil
		}

		if clearKeyRegex.Match([]byte(stdout)) {
			return BITLOCKERSTATE_CLEARKEY, nil
		}
	}

	if err != nil {
		return BITLOCKERSTATE_UNKNOWN, err
	}

	return BITLOCKERSTATE_UNKNOWN, fmt.Errorf("Failed to determine BitLocker status for %s", partition)
}

func WindowsOpenBitLockerPartition(partition string, encryptionKey string) error {
	if !util.PathExists(bitLockerMountPath) {
		err := os.MkdirAll(bitLockerMountPath, 0o755)
		if err != nil {
			return fmt.Errorf("Failed to create mount target %q", bitLockerMountPath)
		}
	}

	if encryptionKey == "" {
		_, err := subprocess.RunCommand("dislocker-fuse", "-V", partition, "--clearkey", "--", bitLockerMountPath)
		return err
	}

	_, err := subprocess.RunCommand("dislocker-fuse", "-V", partition, "--recovery-password="+encryptionKey, "--", bitLockerMountPath)
	return err
}

// WindowsInjectDrivers prepares the imported Windows disks with drivers and agent settings.
func WindowsInjectDrivers(ctx context.Context, distroVersion string, osArchitecture, isoFile string, agent *migrationAPI.IncusAgentConfig, dryRun bool) error {
	slog.Info("Preparing to inject Windows drivers into VM")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Clear any existing logs from a previousr run.
	err := os.RemoveAll(filepath.Join("/tmp", logDir))
	if err != nil {
		return err
	}

	err = os.MkdirAll(filepath.Join("/tmp", logDir), 0o755)
	if err != nil {
		return err
	}

	versionCode, err := osinfo.MapWindowsVersionToAbbrev(distroVersion)
	if err != nil {
		return err
	}

	err = cleanupClones()
	if err != nil {
		return fmt.Errorf("Failed to attempt cleanup of stale clone state")
	}

	defer func() { _ = cleanupClones() }()

	mainParent, mainPartition, recoveryParent, recoveryPartition, recoveryExists, err := DetermineWindowsPartitions(versionCode)
	if err != nil {
		return err
	}

	plan := map[string]mountInfo{mainPartition: {
		Parent:  mainParent,
		Path:    mainPartition,
		Type:    PARTITION_TYPE_PLAIN,
		Options: []string{},
		Root:    true,
	}}

	if !recoveryExists {
		slog.Warn("Windows recovery partition was not found!")
	}

	if dryRun {
		mappings, err := setupDiskClone(plan)
		if err != nil {
			return err
		}

		for src, clone := range mappings[""] {
			if src == mainParent {
				clonePart, err := getMatchingPartition(mainPartition, clone)
				if err != nil {
					return err
				}

				mainPartition = clonePart
				break
			}
		}

		err = ensureMountIsLoop(mainPartition, PARTITION_TYPE_PLAIN)
		if err != nil {
			return fmt.Errorf("Unexpected main partition location: %w", err)
		}

		if recoveryExists {
			for src, clone := range mappings[""] {
				if src == recoveryParent {
					clonePart, err := getMatchingPartition(recoveryPartition, clone)
					if err != nil {
						return err
					}

					recoveryPartition = clonePart
					break
				}
			}

			err = ensureMountIsLoop(recoveryPartition, PARTITION_TYPE_PLAIN)
			if err != nil {
				return fmt.Errorf("Unexpected recovery partition location: %w", err)
			}
		}
	}

	c := internalUtil.UnixHTTPClient("/dev/incus/sock")
	reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
	defer reqCancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://unix.socket/1.0/config/user.migration.hwaddrs", nil)
	if err != nil {
		return err
	}

	resp, err := c.Do(req)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return err
	}

	var hwAddrs []string
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}

		if string(out) != "not found" {
			hwAddrs = strings.Split(string(out), " ")
		}
	}

	// Mount the virtio drivers image.
	err = DoMount(isoFile, driversMountPath, []string{"-o", "loop"})
	if err != nil {
		return err
	}

	defer func() { _ = DoUnmount(driversMountPath) }()

	// Get the BitLocker status.
	bitLockerStatus, err := WindowsDetectBitLockerStatus(mainPartition)
	if err != nil {
		return err
	}

	// Mount the main Windows partition.
	switch bitLockerStatus {
	case BITLOCKERSTATE_UNENCRYPTED:
		err = DoMount(mainPartition, windowsMainMountPath, nil)
		if err != nil {
			return err
		}

		defer func() { _ = DoUnmount(windowsMainMountPath) }()
	case BITLOCKERSTATE_CLEARKEY:
		err = WindowsOpenBitLockerPartition(mainPartition, "")
		if err != nil {
			return err
		}

		defer func() { _ = DoUnmount(bitLockerMountPath) }()

		// Sometimes mount gets confused and tries to mount as ext4, so explicitly set ntfs-3g.
		err = DoMount(filepath.Join(bitLockerMountPath, "dislocker-file"), windowsMainMountPath, []string{"-o", "loop", "-t", "ntfs-3g"})
		if err != nil {
			return err
		}

		defer func() { _ = DoUnmount(windowsMainMountPath) }()
	default:
		// TODO -- Handle passing in of a recovery key for mounting BitLocker partition.
		return fmt.Errorf("BitLocker without a clear key detected; bailing out for now")
	}

	// Mount the Windows recovery partition.

	if recoveryExists {
		err = DoMount(recoveryPartition, windowsRecoveryMountPath, nil)
		if err != nil {
			return err
		}

		defer func() { _ = DoUnmount(windowsRecoveryMountPath) }()
	}

	// The cloned disk takes longer to populate, so wait an initial 10s before commencing.
	if dryRun {
		time.Sleep(10 * time.Second)
	}

	// ntfs-3g is a FUSE-backed file system; the newly mounted file systems might not be ready right away, so wait until they are.
	mountCheckTries := 0

	for !util.PathExists(filepath.Join(windowsMainMountPath, internalUtil.WindowsDirectory(versionCode))) || (recoveryExists && !util.PathExists(filepath.Join(windowsRecoveryMountPath, "Recovery"))) {
		maxTries := 100
		interval := 100 * time.Millisecond
		if dryRun {
			// Increase the wait duration so sub-files populate too.
			maxTries = 10
			interval = 5 * time.Second
		}

		if mountCheckTries > maxTries {
			return fmt.Errorf("Windows partitions failed to mount properly; can't inject drivers")
		}

		slog.Warn("Windows partition failed to mount properly, retrying", slog.Int("retries", mountCheckTries))

		mountCheckTries++
		time.Sleep(interval)
	}

	// Finally get around to injecting the drivers.
	err = injectDriversHelper(ctx, versionCode, osArchitecture, recoveryExists)
	if err != nil {
		return err
	}

	if versionCode != "2k3" {
		err = configureIncusAgent(windowsMainMountPath, filepath.Join("Program Files", "Incus-Agent", "incus-agent.yml"), agent)
		if err != nil {
			return err
		}

		// Disable VM tools.
		err = injectScript(ctx, "hivex-disable-vm-tools.sh", filepath.Join("/tmp", "hivex-disable-vm-tools.sh"), true)
		if err != nil {
			return err
		}

		// Run CPU hotplug workarounds.
		err = injectScript(ctx, "hivex-cpu-hotplug-compat.sh", filepath.Join("/tmp", "hivex-cpu-hotplug-compat.sh"), true)
		if err != nil {
			return err
		}

		// Add the first-boot script.
		err = injectScript(ctx, "first-boot.ps1", filepath.Join(windowsMainMountPath, "migration-manager-first-boot.ps1"), false)
		if err != nil {
			return err
		}

		// Inject the service for the first-boot script.
		err = injectScript(ctx, "hivex-first-boot.sh", filepath.Join("/tmp", "hivex-first-boot.sh"), true)
		if err != nil {
			return err
		}

		mountIDs, err := GetWindowsMounts(windowsMainMountPath)
		if err != nil {
			return err
		}

		if len(mountIDs) > 0 {
			err = os.WriteFile(filepath.Join(windowsMainMountPath, "migration_manager_disk_ids"), []byte(mountIDs), 0o755)
			if err != nil {
				return err
			}

			// Add the first-boot script for disk reassignment.
			err = injectScript(ctx, "virtio-assign-diskcfg.ps1", filepath.Join(windowsMainMountPath, "migration-manager-virtio-assign-diskcfg.ps1"), false)
			if err != nil {
				return err
			}
		}

		// Re-assign network configs to the new NIC if we have MACs.
		if len(hwAddrs) > 0 && internalUtil.SupportsNetworkAssignment(versionCode) {
			err = injectScript(ctx, "virtio-assign-netcfg.ps1", filepath.Join(windowsMainMountPath, "migration-manager-virtio-assign-netcfg.ps1"), false)
			if err != nil {
				return err
			}

			err = injectScript(ctx, "hivex-assign-netcfg.sh", filepath.Join("/tmp", "hivex-assign-netcfg.sh"), true, hwAddrs...)
			if err != nil {
				return err
			}
		}
	}

	if !dryRun {
		srcDir := filepath.Join("/tmp", logDir)
		tgtDir := filepath.Join(windowsMainMountPath, "AppData", logDir)
		err = internalUtil.DirCopy(srcDir, tgtDir)
		if err != nil {
			return err
		}
	}

	slog.Info("Successfully injected drivers!")
	return nil
}

func injectDriversHelper(ctx context.Context, windowsVersion string, windowsArchitecture string, recoveryExists bool) error {
	cacheDir := "/tmp/inject-drivers"
	err := os.MkdirAll(cacheDir, 0o700)
	if err != nil {
		return err
	}

	logrus := logger.SlogBackedLogrus()

	repackUtil := windows.NewRepackUtil(cacheDir, ctx, logrus)

	logrusWriter := logrus.Writer()
	defer func() { _ = logrusWriter.Close() }()
	repackUtil.SetOutput(logrusWriter, logrusWriter)

	var reWim string
	var reWimInfo windows.WimInfo
	if recoveryExists {
		reWim, err = shared.FindFirstMatch(windowsRecoveryMountPath, "Recovery/WindowsRE", "winre.wim")
		if err != nil {
			return fmt.Errorf("Unable to find winre.wim: %w", err)
		}

		reWimInfo, err = repackUtil.GetWimInfo(reWim)
		if err != nil {
			return fmt.Errorf("Failed to get RE wim info: %w", err)
		}

		windowsArchitecture = windows.DetectWindowsArchitecture(reWimInfo.Architecture(1))
		if windowsVersion == "" {
			windowsVersion = windows.DetectWindowsVersion(reWimInfo.Name(1))
		}
	} else {
		windowsArchitecture = windows.DetectWindowsArchitecture(windowsArchitecture)
		windowsVersion = windows.DetectWindowsVersion(windowsVersion)
	}

	if windowsVersion == "" {
		return fmt.Errorf("Failed to detect Windows version")
	}

	if windowsArchitecture == "" {
		return fmt.Errorf("Failed to detect Windows architecture")
	}

	repackUtil.SetWindowsVersionArchitecture(windowsVersion, windowsArchitecture)

	// Inject drivers into the RE wim image.
	if recoveryExists {
		err = checkRecoverySpace(&repackUtil, reWim, reWimInfo)
		if err != nil {
			return err
		}

		err = repackUtil.InjectDriversIntoWim(reWim, reWimInfo, driversMountPath)
		if err != nil {
			return fmt.Errorf("Failed to modify wim %q: %w", reWim, err)
		}
	}

	// Inject drivers into the Windows install.
	err = repackUtil.InjectDrivers(windowsMainMountPath, driversMountPath)
	if err != nil {
		return fmt.Errorf("Failed to inject drivers: %w", err)
	}

	return nil
}

// checkRecoverySpace returns an error if the recovery partition can't hold the drivers injected into the RE wim image.
func checkRecoverySpace(repackUtil *windows.RepackUtil, reWim string, reWimInfo windows.WimInfo) error {
	needed, err := repackUtil.EstimateWimInjectionSize(reWim, reWimInfo, driversMountPath, 0)
	if err != nil {
		return fmt.Errorf("Failed to estimate space needed to modify wim %q: %w", reWim, err)
	}

	var stat unix.Statfs_t
	err = unix.Statfs(windowsRecoveryMountPath, &stat)
	if err != nil {
		return fmt.Errorf("Failed to get recovery partition usage: %w", err)
	}

	capacity := int64(stat.Blocks) * stat.Bsize
	used := int64(stat.Blocks-stat.Bfree) * stat.Bsize

	slog.Info("Estimating required WIM size", slog.String("needed", units.GetByteSizeStringIEC(needed, 1)), slog.String("free", units.GetByteSizeStringIEC(capacity-used, 1)), slog.String("total", units.GetByteSizeStringIEC(capacity, 1)))

	if used+needed > capacity {
		return fmt.Errorf("Unable to inject drivers into recovery partition: %s needed, %s free", units.GetByteSizeStringIEC(needed, 1), units.GetByteSizeStringIEC(capacity-used, 1))
	}

	return nil
}

func parseWindowsMountID(b string) (string, error) {
	bytes, err := hex.DecodeString(strings.ReplaceAll(b, ",", ""))
	if err != nil {
		return "", err
	}

	switch len(bytes) {
	case 24:
		var guidBytes [16]byte
		copy(guidBytes[:], bytes[8:])
		return "{" + guid.FromWindowsArray(guidBytes).String() + "}", nil
	case 12:
		return fmt.Sprintf("%d", binary.LittleEndian.Uint32(bytes[:4])), nil
	default:
		return "", fmt.Errorf("Unknown byte sequence %q", b)
	}
}

func GetWindowsMounts(rootPath string) (string, error) {
	records, err := subprocess.RunCommand("hivexregedit", "--export", "--prefix", "HKLM/SYSTEM", filepath.Join(rootPath, "Windows/System32/config/SYSTEM"), "MountedDevices")
	if err != nil {
		return "", fmt.Errorf("Failed to read mounted devices from registry: %w", err)
	}

	seen := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(records))
	var b strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, `"\\DosDevices\\`) {
			parts := strings.Split(line, ":")
			if len(parts) != 3 {
				continue
			}

			id, err := parseWindowsMountID(parts[2])
			if err != nil {
				// The path may not have been assigned to any disk we can parse, so just log and continue.
				slog.Warn("Could not parse Windows drive location", slog.String("letter", parts[0]), slog.Any("error", err))
				continue
			}

			if !seen[id] {
				_, err := b.WriteString(id + "\n")
				if err != nil {
					return "", err
				}

				seen[id] = true
			}
		}
	}

	return b.String(), nil
}
