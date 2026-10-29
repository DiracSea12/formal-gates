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
type preservedPrompts struct {
	entries []PackageEntry
	deleted []string
}

func preservedInstallPrompts(registryPath, target string, source PackageReceiptReport) (preservedPrompts, error) {
	if !exists(target) {
		return preservedPrompts{}, nil
	}
	current, err := PackageReceipt(target)
	if err != nil {
		return preservedPrompts{}, err
	}
	var report InstallReport
	data, readErr := os.ReadFile(registryPath + ".install.json")
	if readErr == nil {
		if err := json.Unmarshal(data, &report); err != nil {
			return preservedPrompts{}, fmt.Errorf("prompt baseline receipt %s.install.json is invalid: %w", registryPath, err)
		}
	} else if !os.IsNotExist(readErr) {
		return preservedPrompts{}, readErr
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
	var preserve preservedPrompts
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
			preserve.entries = append(preserve.entries, local)
			continue
		}
		if baselineKnown && !known && !nextExists {
			preserve.entries = append(preserve.entries, local)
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
	for path, original := range baseline {
		next, publishedExists := published[path]
		if !editablePromptPath(path) || seen[path] || !publishedExists {
			continue
		}
		if strings.HasPrefix(path, "gates/") && next.SHA256 == original.SHA256 {
			preserve.deleted = append(preserve.deleted, path)
			continue
		}
		conflicts = append(conflicts, filepath.Join(target, filepath.FromSlash(path))+": local prompt was deleted; choose whether to restore the published file")
	}
	if !baselineKnown {
		_, gateDirErr := os.Stat(filepath.Join(target, "gates"))
		if gateDirErr != nil && !os.IsNotExist(gateDirErr) {
			return preservedPrompts{}, gateDirErr
		}
		legacyWithoutGates := os.IsNotExist(gateDirErr)
		if legacyWithoutGates {
			manifestPath := filepath.Join(target, "formal-gates.manifest.json")
			data, err := os.ReadFile(manifestPath)
			if err == nil {
				var installed manifest
				if err := json.Unmarshal(data, &installed); err != nil {
					return preservedPrompts{}, fmt.Errorf("installed package manifest %s is invalid: %w", manifestPath, err)
				}
				legacyWithoutGates = !manifestContainsPath(installed.Parts, "gates", true)
			} else if !os.IsNotExist(err) {
				return preservedPrompts{}, err
			}
		}
		if !legacyWithoutGates {
			for path := range published {
				if strings.HasPrefix(path, "gates/") && editablePromptPath(path) && !seen[path] {
					conflicts = append(conflicts, filepath.Join(target, filepath.FromSlash(path))+": baseline is unavailable; cannot determine whether the gate was deleted locally")
				}
			}
		}
	}
	if len(conflicts) != 0 {
		sort.Strings(conflicts)
		return preservedPrompts{}, fmt.Errorf("PROMPT_CONFLICT: installation was not changed:\n%s\nBack up the listed local files. To use the published version, copy the corresponding file from %s into the target (remove an obsolete file if the package removed it). To keep or merge local content, put the chosen content in the source package and validate it. Then retry installation; --force does not resolve prompt conflicts", strings.Join(conflicts, "\n"), source.Root)
	}
	return preserve, nil
}
