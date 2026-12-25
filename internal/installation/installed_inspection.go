package installation

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// InstalledRuntimeIssue reports a mismatch with the declared installed runtime or host driver.
func InstalledRuntimeIssue(report InstallReport) string {
	for _, target := range report.Targets {
		installed, err := PackageReceipt(target.TargetPath)
		if err != nil {
			return err.Error()
		}
		declared := map[string]bool{}
		for _, file := range installed.Entries {
			declared[file.Path] = true
		}
		if target.Host != "" && target.HookConfig != "" {
			adapter, err := platformAdapterFor(target.Host)
			if err != nil {
				return err.Error()
			}
			for _, driver := range adapter.hook.drivers {
				if !declared[driver.source] {
					return "host driver source is not declared: " + driver.source
				}
				payload, err := readHostDriver(PackageReceiptReport{Root: target.TargetPath, Entries: target.Manifest}, driver)
				if err != nil {
					return err.Error()
				}
				path := filepath.Join(target.TargetPath, filepath.FromSlash(driver.target))
				installed, err := os.ReadFile(path)
				if err != nil {
					return fmt.Sprintf("installed host driver %s: %v", slash(path), err)
				}
				if !bytes.Equal(installed, payload) {
					return "installed host driver differs from candidate source: " + slash(path)
				}
				declared[driver.target] = true
			}
		}
		var found []string
		err = filepath.WalkDir(target.TargetPath, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if isScriptRuntimeExtension(entry.Name()) {
				rel, err := filepath.Rel(target.TargetPath, path)
				if err != nil {
					return err
				}
				if !declared[filepath.ToSlash(rel)] {
					found = append(found, slash(path))
				}
			}
			return nil
		})
		if err != nil {
			return err.Error()
		}
		if len(found) > 0 {
			return "installed script runtime files: " + strings.Join(found, ", ")
		}
		if strings.TrimSpace(target.HookConfig) != "" {
			text, err := readText(target.HookConfig)
			if err != nil {
				return err.Error()
			}
			lower := strings.ToLower(text)
			for _, marker := range []string{".ps1", "powershell", "pwsh", "python", "node", "bash"} {
				if strings.Contains(lower, marker) {
					return "hook config contains script runtime marker " + marker
				}
			}
		}
	}
	return ""
}

// InstalledManagedRuleIssue checks that the installed guidance contains one managed rule.
func InstalledManagedRuleIssue(report InstallReport, latest string) string {
	for _, target := range report.Targets {
		if strings.TrimSpace(target.ManagedRulePath) == "" {
			continue
		}
		text, err := readText(target.ManagedRulePath)
		if err != nil {
			return err.Error()
		}
		if strings.Count(text, latest) != 1 {
			return fmt.Sprintf("host instruction rule count for %s is %d", target.ManagedRulePath, strings.Count(text, latest))
		}
		if strings.Count(text, hostInstructionsStartMarker) != 1 || strings.Count(text, hostInstructionsEndMarker) != 1 {
			return "host instruction markers did not converge in " + target.ManagedRulePath
		}
	}
	return ""
}

// UninstalledRuntimeIssue checks that the target and installer-owned host content were removed.
func UninstalledRuntimeIssue(report UninstallReport) string {
	for _, target := range report.Targets {
		if exists(target.TargetPath) {
			return "formal-gates runtime remains at " + target.TargetPath
		}
		if target.ManagedRulePath != "" && isFile(target.ManagedRulePath) {
			text, err := readText(target.ManagedRulePath)
			if err != nil {
				return err.Error()
			}
			if strings.Contains(text, hostInstructionsStartMarker) || strings.Contains(text, hostInstructionsEndMarker) {
				return "host instruction markers remain in " + target.ManagedRulePath
			}
		}
		if target.HookConfig != "" && isFile(target.HookConfig) {
			text, err := readText(target.HookConfig)
			if err != nil {
				return err.Error()
			}
			if strings.Contains(strings.ToLower(text), "formal-gates") {
				return "installer-owned hook remains in " + target.HookConfig
			}
		}
	}
	return ""
}
