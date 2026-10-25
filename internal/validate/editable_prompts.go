package validate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Only direct prompt MD files are editable runtime inputs. Scripts, package
// metadata, documentation and every other installed byte retain their identity.
func editablePromptPath(path string) bool {
	if path == "prompts/reviewer-base.md" {
		return true
	}
	dir := filepath.ToSlash(filepath.Dir(path))
	return (dir == "prompts/actions" || dir == "prompts/shared" || dir == "gates") && filepath.Ext(path) == ".md"
}

func packageEntriesDigest(entries []PackageEntry) string {
	hash := sha256.New()
	for _, entry := range entries {
		fmt.Fprintf(hash, "%s\x00%o\x00%d\x00%s\n", entry.Path, entry.Mode, entry.Size, entry.SHA256)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func runtimePackageDigest(entries []PackageEntry) string {
	immutable := make([]PackageEntry, 0, len(entries))
	for _, entry := range entries {
		if !editablePromptPath(entry.Path) {
			immutable = append(immutable, entry)
		}
	}
	return packageEntriesDigest(immutable)
}

// The install receipt owns the published prompt baseline. The staged install
// tree owns preservation; conflicts are reported before any target is replaced.
func preservedInstallPrompts(registryPath, target string, source PackageReceiptReport) ([]PackageEntry, error) {
	if !exists(target) {
		return nil, nil
	}
	current, err := PackageReceipt(target)
	if err != nil {
		return nil, err
	}
	var report InstallReport
	data, readErr := os.ReadFile(registryPath + ".install.json")
	if readErr == nil {
		if err := json.Unmarshal(data, &report); err != nil {
			return nil, fmt.Errorf("prompt baseline receipt %s.install.json is invalid: %w", registryPath, err)
		}
	} else if !os.IsNotExist(readErr) {
		return nil, readErr
	}
	baseline := map[string]PackageEntry{}
	baselineKnown := false
	for _, installed := range report.Targets {
		if canonicalRegistryPath(installed.TargetPath) == canonicalRegistryPath(target) {
			baselineKnown = len(installed.Manifest) != 0
			for _, entry := range installed.Manifest {
				baseline[entry.Path] = entry
			}
			break
		}
	}
	published := map[string]PackageEntry{}
	for _, entry := range source.Entries {
		published[entry.Path] = entry
	}
	seen := map[string]bool{}
	var preserve []PackageEntry
	var conflicts []string
	for _, local := range current.Entries {
		if !editablePromptPath(local.Path) {
			continue
		}
		seen[local.Path] = true
		next, nextExists := published[local.Path]
		original, known := baseline[local.Path]
		if nextExists && local.SHA256 == next.SHA256 {
			continue
		}
		if known && local.SHA256 == original.SHA256 {
			continue
		}
		if known && nextExists && next.SHA256 == original.SHA256 {
			preserve = append(preserve, local)
			continue
		}
		if baselineKnown && !known && !nextExists {
			preserve = append(preserve, local)
			continue
		}
		reason := "published and local contents differ; baseline is unavailable"
		if known && !nextExists {
			reason = "locally modified prompt is removed or renamed by the package"
		} else if known {
			reason = "both local and published contents changed"
		} else if baselineKnown {
			reason = "local and published additions at the same path differ"
		}
		conflicts = append(conflicts, filepath.Join(target, filepath.FromSlash(local.Path))+": "+reason)
	}
	for path := range baseline {
		if _, publishedExists := published[path]; editablePromptPath(path) && !seen[path] && publishedExists {
			conflicts = append(conflicts, filepath.Join(target, filepath.FromSlash(path))+": local prompt was deleted; choose whether to restore the published file")
		}
	}
	if len(conflicts) != 0 {
		sort.Strings(conflicts)
		return nil, fmt.Errorf("PROMPT_CONFLICT: installation was not changed:\n%s\nBack up the listed local files. To use the published version, copy the corresponding file from %s into the target (remove an obsolete file if the package removed it). To keep or merge local content, put the chosen content in the source package and validate it. Then retry installation; --force does not resolve prompt conflicts", strings.Join(conflicts, "\n"), source.Root)
	}
	return preserve, nil
}
