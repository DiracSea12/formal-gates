package installation

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/prompts"
	"formal-gates/internal/validate"
	"os"
	"slices"

	"path/filepath"
	"runtime"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

var requiredFiles = []string{
	"SKILL.md",
	"README.md",
	"README_EN.md",
	"formal-gates.manifest.json",
	"definitions/workflow.json",
	"agents/openai.yaml",
	"prompts/reviewer-base.md",
	"references/install-and-hooks.md",
	"references/user-configuration.md",
	"references/local-validation.md",
	"references/vcs-snapshots.md",
}

var requiredDirs = []string{
	"agents",
	"prompts",
	"prompts/actions",
	"gates",
	"bin",
	"cmd",
	"internal",
	"references",
	"definitions",
}

var requiredPublishedDocuments = []string{
	"CHANGELOG.md",
	"LICENSE",
	"openspec/changes/orchestration-pipeline-engine/master-requirements.md",
	"refactor-plan/final-implementation-draft.md",
	"refactor-plan/adr-001-typed-authoring-compiled-canonical-definitions.md",
	"refactor-plan/adr-002-development-batching-and-verification-tiers.md",
}

var knownManifestParts = []string{
	"go.mod", ".github/workflows/portable-validation.yml",
	"SKILL.md",
	"README.md",
	"README_EN.md",
	"formal-gates.manifest.json",
	"bin/",
	"references/",
	"cmd/",
	"internal/",
	"agents/",
	"prompts/",
	"gates/",
	"definitions/",
}

func nativePackageFiles() []string {
	files := []string{
		"internal/harness/native_dsh.mjs",
		"internal/harness/zcode_credential.mjs",
		"internal/harness/native_workbuddy.mjs",
	}
	for _, adapter := range platformAdapters {
		for _, driver := range adapter.hook.drivers {
			files = append(files, driver.source)
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

type manifest struct {
	Name     string         `json:"name"`
	Hosts    []manifestHost `json:"hosts"`
	Parts    []string       `json:"package_parts"`
	Installs []string       `json:"install_commands"`
	Commands []string       `json:"verification_commands"`
	Notes    []string       `json:"validation_notes"`
	Caveats  []string       `json:"support_caveats"`
}

type manifestHost struct {
	Name         string            `json:"name"`
	Support      string            `json:"support"`
	Capabilities map[string]string `json:"capabilities"`
	Caveat       string            `json:"caveat"`
}

func Package(root string) Result {
	_, result := ValidatePackage(root)
	return result
}

// ValidatePackage returns the receipt observed by this package validation.
func ValidatePackage(root string) (PackageReceiptReport, Result) {
	root = lifecycle.CleanRoot(root)
	var result Result
	// A package is an immutable input to installation.  Walk it with Lstat and
	// reject symlink entries before any normal content checks so prompts/gates
	// cannot silently point back to a mutable development worktree.
	receipt, err := PackageReceipt(root)
	if err != nil {
		result.add("package", fmt.Sprintf("immutable package validation failed: %v", err))
	}

	for _, dir := range requiredDirs {
		path := filepath.Join(root, filepath.FromSlash(dir))
		if !isDir(path) {
			result.add(dir, "required package directory is missing")
		}
	}
	for _, file := range slices.Concat(requiredFiles, requiredPublishedDocuments, nativePackageFiles()) {
		path := filepath.Join(root, filepath.FromSlash(file))
		if !isFile(path) {
			result.add(file, "required package file is missing")
		}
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
	knownParts := slices.Concat(knownManifestParts, requiredPublishedDocuments, nativePackageFiles())
	for _, part := range doc.Parts {
		if !slices.Contains(knownParts, part) {
			result.add("formal-gates.manifest.json", fmt.Sprintf("package_parts lists unsupported target %q", part))
		}
	}
	for _, part := range knownParts {
		if !slices.Contains(doc.Parts, part) {
			result.add("formal-gates.manifest.json", "package_parts missing "+part)
		}
	}
	if len(doc.Commands) == 0 {
		result.add("formal-gates.manifest.json", "verification_commands must include a repo-local command")
	}
	if !slices.Contains(doc.Installs, nativeInstallCommandExample()) {
		result.add("formal-gates.manifest.json", "install_commands must include the release bootstrap entry")
	}
	if !slices.Contains(doc.Commands, nativeBinaryCommand()) {
		result.add("formal-gates.manifest.json", "verification_commands must include the built native binary package validation command")
	}
	if slices.Contains(doc.Commands, "go run ./cmd/formal-gates package validate --root .") {
		result.add("formal-gates.manifest.json", "verification_commands must not use go run as the installed/package validation proof")
	}
	for _, host := range requiredManifestHosts() {
		found := findHost(doc.Hosts, host)
		if found == nil {
			result.add("formal-gates.manifest.json", "hosts missing "+host)
			continue
		}
		for _, key := range []string{"readable_skill_support", "install_guidance", "hook_configuration", "hook_blocking_live_canary"} {
			if strings.TrimSpace(found.Capabilities[key]) == "" {
				result.add("formal-gates.manifest.json", fmt.Sprintf("host %s missing capability %s", host, key))
			}
		}
		if strings.TrimSpace(found.Caveat) == "" {
			result.add("formal-gates.manifest.json", "host "+host+" missing caveat")
		}
		if strings.Contains(strings.ToLower(found.Capabilities["hook_blocking_live_canary"]), "proven") {
			result.add("formal-gates.manifest.json", "host "+host+" must not claim proven hook blocking without an evidence path")
		}
	}
	if !containsText(doc.Caveats, "live canary") {
		result.add("formal-gates.manifest.json", "support_caveats must preserve live canary wording")
	}
}

// Manifest directory parts include their descendants. Directory traversal may
// also reach an explicitly declared file under an ignored parent directory.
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

func nativeBinaryCommand() string {
	if runtime.GOOS == "windows" {
		return "bin\\formal-gates.exe package validate --root ."
	}
	return "bin/formal-gates package validate --root ."
}

func nativeInstallCommandExample() string {
	if runtime.GOOS == "windows" {
		return "install.bat -Version vX.Y.Z -TargetHost claude -Scope global -Force"
	}
	return "./install.command --version vX.Y.Z --host claude --scope global --force"
}

// NativeBinaryName returns the package and launcher executable name for this platform.
func NativeBinaryName() string {
	if runtime.GOOS == "windows" {
		return "formal-gates.exe"
	}
	return "formal-gates"
}

func containsText(values []string, expected string) bool {
	expected = strings.ToLower(expected)
	for _, value := range values {
		if strings.Contains(strings.ToLower(value), expected) {
			return true
		}
	}
	return false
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
