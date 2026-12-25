package installation

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"formal-gates/internal/engine/vcs"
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
	dshClientDriver    = hostDriver{source: "internal/validate/dsh_client.js", target: "plugin/client.js"}
	dshPluginManifest  = hostDriver{source: "internal/validate/dsh_plugin.json", target: "plugin/package.json"}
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

func readHookPackagePayload(source PackageReceiptReport, target installTarget, hook hookCapability) (map[string][]byte, error) {
	files := make(map[string][]byte, len(hook.drivers)+len(hook.generatedFiles))
	for _, driver := range hook.drivers {
		payload, err := readHostDriver(source, driver)
		if err != nil {
			return nil, err
		}
		if len(payload) == 0 {
			return nil, fmt.Errorf("candidate host driver payload is required: %s", driver.source)
		}
		files[driver.target] = payload
	}
	for path, render := range hook.generatedFiles {
		body, err := json.Marshal(render(target))
		if err != nil {
			return nil, fmt.Errorf("encode host file %s: %w", path, err)
		}
		files[path] = body
	}
	return files, nil
}

func installHookPayload(target installTarget, source, installed PackageReceiptReport, records []RegistryRecord, skipHooks bool) (map[string][]byte, error) {
	if target.hookConfig == "" {
		return nil, nil
	}
	adapter, err := platformAdapterFor(target.host)
	if err != nil {
		return nil, err
	}
	if skipHooks {
		keep, err := retainInstalledHookPayload(target, installed, records, adapter.hook)
		if err != nil || !keep {
			return nil, err
		}
	}
	return readHookPackagePayload(source, target, adapter.hook)
}

func retainInstalledHookPayload(target installTarget, installed PackageReceiptReport, records []RegistryRecord, hook hookCapability) (bool, error) {
	if len(hook.drivers) == 0 || installed.Root == "" {
		return false, nil
	}
	for _, record := range records {
		if !strings.EqualFold(record.Status, "active") || !vcs.SamePath(record.Target, target.targetPath) || !validAdmissionRegistryRecord(record) {
			continue
		}
		hasDriver := slices.ContainsFunc(hook.drivers, func(driver hostDriver) bool {
			return slices.ContainsFunc(installed.Entries, func(entry PackageEntry) bool { return entry.Path == driver.target })
		})
		if !hasDriver {
			owner := target
			owner.launcherPath = record.LauncherPath
			if hook.registered == nil || record.HookConfig == "" ||
				!vcs.SamePath(record.HookConfig, target.hookConfig) || !hook.registered(owner) {
				continue
			}
		}
		_, err := registeredTargetIdentity(record, installed)
		return err == nil, err
	}
	return false, nil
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
