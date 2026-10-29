package validate

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// hostDriver is a module the host loads from the install target. Its only
// source is a file declared in the candidate package's package_parts: the
// installer reads those bytes from the admitted package receipt and writes
// them to the host's load path, so the installed driver always equals the
// candidate source regardless of which binary performs the installation.
type hostDriver struct {
	source string // package-relative source path
	target string // install-target-relative path the host loads
}

var (
	claudeWorkerDriver = hostDriver{source: "internal/validate/claude_worker.js", target: "hooks/native_worker.js"}
	codexWorkerDriver  = hostDriver{source: "internal/validate/codex_worker.js", target: "native_worker.js"}
	dshPluginDriver    = hostDriver{source: "internal/validate/dsh_plugin.mjs", target: dshPluginFileRel}
)

const hostDriverFileMode = 0o600

// readHostDriver returns the candidate driver bytes only when they still match
// the immutable package receipt that admitted the candidate.
func readHostDriver(source PackageReceiptReport, driver hostDriver) ([]byte, error) {
	for _, entry := range source.Entries {
		if entry.Path != driver.source {
			continue
		}
		body, err := os.ReadFile(filepath.Join(source.Root, filepath.FromSlash(driver.source)))
		if err != nil {
			return nil, err
		}
		if int64(len(body)) != entry.Size || fmt.Sprintf("%x", sha256.Sum256(body)) != entry.SHA256 {
			return nil, fmt.Errorf("candidate host driver differs from immutable source package: %s", driver.source)
		}
		return body, nil
	}
	return nil, fmt.Errorf("candidate host driver is missing from immutable source package: %s", driver.source)
}

// hostDriverFor returns the driver the target's host loads, if any.
func hostDriverFor(target installTarget) (hostDriver, bool, error) {
	adapter, err := platformAdapterFor(target.host)
	if err != nil {
		return hostDriver{}, false, err
	}
	driver := adapter.hook.driver
	return driver, driver.source != "", nil
}

func writeHostDriver(target installTarget, driver hostDriver) error {
	if target.driverPayload == nil {
		return fmt.Errorf("candidate host driver payload is required: %s", driver.source)
	}
	destination := filepath.Join(target.targetPath, filepath.FromSlash(driver.target))
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	return os.WriteFile(destination, target.driverPayload, hostDriverFileMode)
}

// hookPackageEntry describes one installer-written hook file as the package
// receipt observes it in the install target.
func hookPackageEntry(path string, body []byte) PackageEntry {
	mode := uint32(hostDriverFileMode)
	if runtime.GOOS == "windows" {
		// Windows reports writable regular files with permission bits 0666.
		mode = 0o666
	}
	return PackageEntry{Path: path, Mode: mode, Size: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
}

// installHookPackageFiles lists every file the hook installation writes into
// the target: the host driver plus any host-generated configuration.
func installHookPackageFiles(target installTarget) ([]PackageEntry, error) {
	adapter, err := platformAdapterFor(target.host)
	if err != nil {
		return nil, err
	}
	var files []PackageEntry
	if adapter.hook.driver.source != "" {
		files = append(files, hookPackageEntry(adapter.hook.driver.target, target.driverPayload))
	}
	if adapter.hook.packageFiles != nil {
		files = append(files, adapter.hook.packageFiles(target)...)
	}
	return files, nil
}
