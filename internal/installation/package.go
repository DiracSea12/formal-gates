package installation

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/prompts"
	"formal-gates/internal/validate"
	"os"

	"path/filepath"
	"runtime"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

type manifest struct {
	Name  string         `json:"name"`
	Hosts []manifestHost `json:"hosts"`
	Parts []string       `json:"package_parts"`
}

type manifestHost struct {
	Name    string `json:"name"`
	Support string `json:"support"`
}

func Package(root string) Result {
	_, result := ValidatePackage(root)
	return result
}

// ValidatePackage returns the receipt observed by this package validation.
func ValidatePackage(root string) (PackageReceiptReport, Result) {
	root = lifecycle.CleanRoot(root)
	var result Result
	// A package is an immutable input to installation. The receipt reads every
	// declared file with Lstat, so a missing file or a symlink back to a mutable
	// development worktree is reported before the content checks.
	receipt, err := PackageReceipt(root)
	if err != nil {
		result.add("package", fmt.Sprintf("immutable package validation failed: %v", err))
	}

	if body, err := readText(filepath.Join(root, filepath.FromSlash(codexWorkerDriver.source))); err == nil && body != validate.CodexWorkerProgram() {
		result.add(codexWorkerDriver.source, "Codex worker source differs from embedded native program; rebuild the candidate binary")
	}

	validateSkillFrontmatter(root, &result)
	validateNativeBinary(root, &result)
	validateManifest(root, &result)
	validatePromptCatalog(root, &result)
	validateManagedRuleSource(root, &result)
	return receipt, result
}

func validatePromptCatalog(root string, result *Result) {
	if _, err := prompts.LoadPromptCatalog(root); err != nil {
		result.add("prompts/gates", err.Error())
	}
}

func validateManagedRuleSource(root string, result *Result) {
	if _, err := LoadManagedRule(root); err != nil {
		result.add(managedRuleSourceRelativePath, err.Error())
	}
}

func validateNativeBinary(root string, result *Result) {
	rel := filepath.ToSlash(filepath.Join("bin", NativeBinaryName()))
	path := filepath.Join(root, filepath.FromSlash(rel))
	if !isFile(path) {
		result.add(rel, "built native CLI binary is missing; build ./cmd/formal-gates before package validation")
		return
	}
	if err := validateBinaryFormat(path); err != nil {
		result.add(rel, err.Error())
	}
}

func validateSkillFrontmatter(root string, result *Result) {
	path := filepath.Join(root, "SKILL.md")
	text, err := readText(path)
	if err != nil {
		result.add("SKILL.md", fmt.Sprintf("cannot read skill entrypoint: %v", err))
		return
	}
	if !strings.HasPrefix(text, "---\n") {
		result.add("SKILL.md", "frontmatter block is missing")
	}
	for _, required := range []string{"name: formal-gates", "description:", "# Formal Gates"} {
		if !strings.Contains(text, required) {
			result.add("SKILL.md", "missing required entrypoint text: "+required)
		}
	}
}

func validateManifest(root string, result *Result) {
	doc, err := loadPackageManifest(root)
	if err != nil {
		result.add("formal-gates.manifest.json", fmt.Sprintf("cannot read manifest: %v", err))
		return
	}
	if doc.Name != "formal-gates" {
		result.add("formal-gates.manifest.json", "manifest name must be formal-gates")
	}
	for _, host := range unknownManifestHosts(doc.Hosts) {
		result.add("formal-gates.manifest.json", fmt.Sprintf("manifest lists unsupported host target %q", host))
	}
	for _, host := range requiredManifestHosts() {
		if findHost(doc.Hosts, host) == nil {
			result.add("formal-gates.manifest.json", "hosts missing "+host)
		}
	}
}

// Manifest directory parts include their descendants. A directory is also part
// of the package when a declared file lies below it.
func manifestContainsPath(parts []string, path string, directory bool) bool {
	for _, part := range parts {
		if path == strings.TrimSuffix(part, "/") || strings.HasSuffix(part, "/") && strings.HasPrefix(path, part) || directory && strings.HasPrefix(part, path+"/") {
			return true
		}
	}
	return false
}

// manifestHostTargetNames derives the manifest target names from the finite
// host registry so adding a host does not require a second production list.
func manifestHostTargetNames() map[string]string {
	names := make(map[string]string)
	for _, descriptor := range host.All() {
		if descriptor.Installable {
			names[descriptor.InstallName] = descriptor.ManifestName
		}
	}
	return names
}

// requiredManifestHosts derives every manifest host entry from the shared
// platform layer: installable platforms contribute their manifest name, then
// platforms that only share readable guidance contribute theirs. Adding a
// platform therefore updates one registry instead of a second
// package-validation list.
func requiredManifestHosts() []string {
	var names []string
	for _, descriptor := range host.All() {
		if descriptor.Installable && descriptor.ManifestName != "" {
			names = append(names, descriptor.ManifestName)
		}
	}
	return append(names, host.ManifestOnlyNames()...)
}

// unregisteredManifestInstallHosts returns the manifest host names the
// requested install targets need but the payload manifest does not register
// with support "host-target". An install into such a host is an unknown
// target for this payload and must be rejected before any target or state is
// created.
func unregisteredManifestInstallHosts(hosts []manifestHost, targets []installTarget) []string {
	var unregistered []string
	seen := map[string]bool{}
	manifestNames := manifestHostTargetNames()
	for _, target := range targets {
		manifestName, known := manifestNames[target.host]
		if !known || seen[manifestName] {
			continue
		}
		seen[manifestName] = true
		found := findHost(hosts, manifestName)
		if found == nil || !strings.EqualFold(strings.TrimSpace(found.Support), "host-target") {
			unregistered = append(unregistered, manifestName)
		}
	}
	return unregistered
}

// NativeBinaryName returns the package and launcher executable name for this platform.
func NativeBinaryName() string {
	if runtime.GOOS == "windows" {
		return "formal-gates.exe"
	}
	return "formal-gates"
}

func findHost(hosts []manifestHost, name string) *manifestHost {
	for i := range hosts {
		if hosts[i].Name == name {
			return &hosts[i]
		}
	}
	return nil
}

func unknownManifestHosts(hosts []manifestHost) []string {
	required := requiredManifestHosts()
	known := make(map[string]bool, len(required))
	for _, host := range required {
		known[host] = true
	}
	unknown := []string{}
	for _, host := range hosts {
		if !known[host.Name] {
			unknown = append(unknown, host.Name)
		}
	}
	return unknown
}

func loadPackageManifest(root string) (manifest, error) {
	data, err := os.ReadFile(filepath.Join(root, "formal-gates.manifest.json"))
	if err != nil {
		return manifest{}, err
	}
	var doc manifest
	if err := json.Unmarshal(data, &doc); err != nil {
		return manifest{}, fmt.Errorf("cannot parse formal-gates.manifest.json: %w", err)
	}
	return doc, nil
}
