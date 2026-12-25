package installation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
	"formal-gates/internal/installation/registry"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// EngineAdmission is the immutable runtime identity selected by the stable
// install registry.  The candidate workflow surface accepts this identity
// only as a launcher-derived value; callers do not choose a runtime, target
// identity, or package digest themselves.
type EngineAdmission struct {
	LauncherPath  string
	RegistryPath  string
	RecordID      string
	Target        string
	Scope         string
	Provider      string // Canonical host ID from the selected registry record.
	PackageDigest string
	Generation    uint64
	Lease         string
	Token         string
	RuntimeFiles  vcs.RuntimeFiles
	record        RegistryRecord
}

// RegisteredProjectRoots returns roots recorded in the installation registry
// and its retained receipt. A global installation records its home namespace,
// not all projects using it.
func RegisteredProjectRoots(home string) ([]string, error) {
	registry := homeRegistryPath(home)
	doc, err := LoadRegistry(registry)
	if os.IsNotExist(err) {
		doc = RegistryDocument{}
	} else if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var roots []string
	add := func(root string) {
		if !filepath.IsAbs(root) {
			return
		}
		root = vcs.CanonicalPath(root)
		if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	for _, record := range doc.Records {
		if !validRegistryRecord(record) || record.ProjectRoot == "" {
			continue
		}
		add(record.ProjectRoot)
	}
	data, err := os.ReadFile(registry + ".install.json")
	if os.IsNotExist(err) {
		return roots, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt InstallReport
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, fmt.Errorf("installation receipt is invalid: %w", err)
	}
	if vcs.CanonicalPath(receipt.Registry) == vcs.CanonicalPath(registry) {
		for _, target := range receipt.Targets {
			add(target.CanonicalPaths["projectRoot"])
		}
	}
	return roots, nil
}

// ErrUnregisteredInstall marks admission failures without changing their public messages.
var ErrUnregisteredInstall = errors.New("UNREGISTERED_INSTALL")

type admissionError struct{ error }

func (err admissionError) Unwrap() []error {
	return []error{ErrUnregisteredInstall, err.error}
}

var errNoEngineAdmission = errors.New("no active registered runtime")

// PrecheckRuntimeFiles selects the same installed runtime as start while
// allowing an unregistered project to preview its requirement offline.
func PrecheckRuntimeFiles(root, packageRoot string) (vcs.RuntimeFiles, error) {
	admission, err := ResolveEngineAdmission(root, packageRoot)
	if strings.TrimSpace(packageRoot) == "" && err != nil {
		_, registryErr := os.Stat(installRegistryPath(InstallOptions{}))
		if errors.Is(registryErr, os.ErrNotExist) || errors.Is(err, errNoEngineAdmission) {
			return vcs.RuntimeFiles{}, nil
		}
	}
	return admission.RuntimeFiles, err
}

// ResolveRunInstallation resolves the run's exact registered installation in
// the original registry namespace before returning its execution snapshot.
func ResolveRunInstallation(original app.Admission) (app.Admission, vcs.RuntimeFiles, error) {
	current, err := resolveEngineAdmissionBinding(original.Root, "", original.InstalledTargetIdentity, false, "", original.RegistryPath)
	if err != nil {
		return app.Admission{}, vcs.RuntimeFiles{}, err
	}
	return app.Admission{RegistryPath: current.RegistryPath, LauncherPath: current.LauncherPath, Target: current.Target, Root: original.Root,
		Provider: current.Provider, PackageDigest: current.PackageDigest, InstalledTargetIdentity: current.RecordID,
		Generation: current.Generation, Lease: current.Lease, Token: current.Token}, current.RuntimeFiles, nil
}

// ProjectRuntimeFiles uses the same installation registry for read-only
// project discovery. A project without a registration remains usable.
func ProjectRuntimeFiles(root string) (vcs.RuntimeFiles, error) {
	registryPath := installRegistryPath(InstallOptions{})
	if _, err := os.Stat(registryPath); os.IsNotExist(err) {
		return vcs.RuntimeFiles{}, nil
	} else if err != nil {
		return vcs.RuntimeFiles{}, err
	}
	doc, err := LoadRegistry(registryPath)
	if err != nil {
		return vcs.RuntimeFiles{}, err
	}
	journal, err := registry.InstallationJournalState(registryPath)
	if err != nil {
		return vcs.RuntimeFiles{}, err
	}
	return appendProjectRuntimeFiles(vcs.RuntimeFiles{}, vcs.CanonicalPath(root), doc.Records, journal.Cleanup, func(record RegistryRecord) bool {
		return launcherInvocationMatches(record.LauncherPath)
	})
}

// appendProjectRuntimeFiles adds the included records applicable to the
// canonical root and the files under it that the registry's committed
// transaction still removes.
func appendProjectRuntimeFiles(files vcs.RuntimeFiles, root string, records []RegistryRecord, cleanup []string, include func(RegistryRecord) bool) (vcs.RuntimeFiles, error) {
	for _, record := range records {
		if !strings.EqualFold(record.Status, "active") {
			continue
		}
		if _, applicable := admissionRecordRootMatch(record, root, true); !applicable || !include(record) || !validRegistryRecord(record) {
			continue
		}
		runtimeFiles, err := registeredRuntimeFiles(record)
		if err != nil {
			return vcs.RuntimeFiles{}, err
		}
		files.Packages = append(files.Packages, runtimeFiles.Packages...)
		files.Files = append(files.Files, runtimeFiles.Files...)
		files.EmptyDirectories = append(files.EmptyDirectories, runtimeFiles.EmptyDirectories...)
		files.ProjectLocations = append(files.ProjectLocations, runtimeFiles.ProjectLocations...)
	}
	cleanupFiles, err := projectCleanupFiles(root, cleanup)
	if err != nil {
		return vcs.RuntimeFiles{}, err
	}
	files.Files = append(files.Files, cleanupFiles...)
	return files, nil
}

// projectCleanupFiles lists the files that remain under root from paths an
// installation transaction removes after its commit. A cleanup running
// concurrently can remove any of them during the walk.
func projectCleanupFiles(root string, cleanup []string) ([]string, error) {
	var files []string
	for _, staged := range cleanup {
		staged = vcs.CanonicalPath(staged)
		relative, err := filepath.Rel(root, staged)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		err = filepath.WalkDir(staged, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				files = append(files, vcs.CanonicalPath(path))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// ResolveEngineAdmission reads the existing install registry and resolves the
// installed package that owns a candidate engine run.  It is deliberately
// read-only: candidates cannot bootstrap, repair, or write the stable
// registry.  Any missing, inactive or conflicting record is a stable
// UNREGISTERED_INSTALL rejection.  The registration identifies the
// installation; VerifyPackage reads its contents.
func ResolveEngineAdmission(root, packageRoot string, registryPath ...string) (EngineAdmission, error) {
	return resolveEngineAdmission(root, packageRoot, "", registryPath...)
}

// ResolveHostedEngineAdmission uses the calling host's applicable installation
// on the shared launcher for new work, preserving its explicit scope.
func ResolveHostedEngineAdmission(root, packageRoot, provider string) (EngineAdmission, error) {
	return resolveEngineAdmissionBinding(root, packageRoot, "", true, provider)
}

// ResolveEngineAdmissionByRecord resolves the immutable launcher admission
// named by a previously-created engine request.  A run stores the registry
// record id as its installed-target identity, so later read/write commands can
// select the project binding even when one stable launcher owns several
// global/project records.  The caller may perform the root-specific binding
// check separately after the run envelope has passed its version barrier.
func ResolveEngineAdmissionByRecord(recordID string, registryPath ...string) (EngineAdmission, error) {
	return resolveEngineAdmission("", "", strings.TrimSpace(recordID), registryPath...)
}

// ResolveEngineAdmissionForRun resolves the run's own record together with its
// launcher and project binding.
func ResolveEngineAdmissionForRun(root, recordID, registryPath string) (EngineAdmission, error) {
	return resolveEngineAdmission(root, "", strings.TrimSpace(recordID), registryPath)
}

// VerifyPackage reads the whole installed package and compares it with its
// registration. A new run starts only on verified contents; from then on the
// registration identifies the installation.
func (admission EngineAdmission) VerifyPackage() error {
	release, err := prompts.ReadLockPackageGate(admission.Target)
	if err != nil {
		return err
	}
	defer release()
	if err := verifyRegisteredTargetIdentity(admission.record); err != nil {
		return admissionError{fmt.Errorf("UNREGISTERED_INSTALL: candidate target identity cannot be verified: %w", err)}
	}
	return nil
}

func resolveEngineAdmission(root, packageRoot, requestedRecordID string, registryNamespace ...string) (EngineAdmission, error) {
	return resolveEngineAdmissionBinding(root, packageRoot, requestedRecordID, true, "", registryNamespace...)
}

func resolveEngineAdmissionBinding(root, packageRoot, requestedRecordID string, requireLauncher bool, callingHost string, registryNamespace ...string) (admission EngineAdmission, err error) {
	defer func() {
		if err != nil {
			err = admissionError{err}
		}
	}()

	root = strings.TrimSpace(root)
	packageRoot = strings.TrimSpace(packageRoot)
	requestedRecordID = strings.TrimSpace(requestedRecordID)
	autoResolve := packageRoot == ""
	if autoResolve && requestedRecordID == "" && callingHost == "" {
		callingHost, _ = host.FromEnvironment()
	}
	var packageAbs string
	if packageRoot != "" {
		var err error
		packageAbs, err = filepath.Abs(packageRoot)
		if err != nil {
			return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: resolve candidate package root: %w", err)
		}
	}
	registryPath := ""
	if len(registryNamespace) != 0 {
		registryPath = strings.TrimSpace(registryNamespace[0])
	} else {
		registryPath = installRegistryPath(InstallOptions{})
	}
	if strings.TrimSpace(registryPath) == "" {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: stable launcher registry path is unavailable")
	}
	journal, err := registry.SettledJournalState(registryPath)
	if err != nil {
		return EngineAdmission{}, err
	}
	if journal.Pending {
		return EngineAdmission{}, registry.ErrPublicationPending
	}
	doc, err := LoadRegistry(registryPath)
	if err != nil {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: stable launcher registry cannot be read: %w", err)
	}
	want := ""
	if !autoResolve {
		want = vcs.CanonicalPath(packageAbs)
	}
	canonicalRoot := ""
	if root != "" {
		canonicalRoot = vcs.CanonicalPath(root)
	}
	candidates := []admissionCandidate{}
	var hostCandidates []admissionCandidate
	var requestedByHost bool
	for _, record := range doc.Records {
		if !strings.EqualFold(record.Status, "active") || requestedRecordID != "" && record.ID != requestedRecordID {
			continue
		}
		target := record.CanonicalPaths["target"]
		if !autoResolve && target != want && callingHost == "" {
			continue
		}
		exactRoot, applicable := admissionRecordRootMatch(record, canonicalRoot, len(registryNamespace) != 0)
		if !applicable {
			continue
		}
		if requireLauncher && (autoResolve || requestedRecordID != "" || callingHost != "") && !launcherInvocationMatches(record.LauncherPath) {
			continue
		}
		if !validAdmissionRegistryRecord(record) {
			continue
		}
		candidate := admissionCandidate{record: record, exactRoot: exactRoot}
		if autoResolve || target == want {
			candidates = append(candidates, candidate)
		}
		if callingHost != "" {
			if descriptor, err := host.Lookup(record.Host); err == nil && descriptor.ID == callingHost {
				hostCandidates = append(hostCandidates, candidate)
				requestedByHost = requestedByHost || target == want
			}
		}
	}
	if len(candidates) == 0 {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: no active registry record matches candidate package root %s: %w", packageAbs, errNoEngineAdmission)
	}
	if autoResolve && callingHost != "" && len(hostCandidates) == 0 {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: no active registry record matches calling host %s: %w", callingHost, errNoEngineAdmission)
	}
	if len(hostCandidates) != 0 && !requestedByHost {
		candidates = hostCandidates
	}
	// An exact project installation takes precedence over a global installation.
	if root != "" {
		hasExact := false
		for _, item := range candidates {
			if item.exactRoot {
				hasExact = true
				break
			}
		}
		if hasExact {
			filtered := candidates[:0]
			for _, item := range candidates {
				if item.exactRoot {
					filtered = append(filtered, item)
				}
			}
			candidates = filtered
		}
	}
	// Multiple records are only a conflict when they describe different
	// installed identities.  Distinct project bindings of the same installed
	// target/package are expected and must not block normal use.
	identityKeys := installedIdentities(candidates)
	if len(identityKeys) > 1 && autoResolve && requestedRecordID == "" &&
		candidates[0].record.Scope == "global" && hasExplicitInstallHome(callingHost) {
		target, err := resolveInstallTarget(callingHost, "global", "", registryPath)
		if err != nil {
			return EngineAdmission{}, err
		}
		candidates = slices.DeleteFunc(candidates, func(candidate admissionCandidate) bool {
			return !vcs.SamePath(candidate.record.Target, target.targetPath)
		})
		identityKeys = installedIdentities(candidates)
	}
	if len(identityKeys) != 1 {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: candidate admission has conflicting active registry records; run from the host you installed for or pass the installed package root")
	}
	// The record order is the registry's canonical order.  When equivalent
	// duplicate rows exist, select the first one deterministically; their
	// identity is the same and therefore they are not a real conflict.
	record := candidates[0].record
	if root != "" && requireLauncher && !launcherInvocationMatches(record.LauncherPath) {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: workflow must be driven by stable launcher %s", record.LauncherPath)
	}
	packageDigest := strings.TrimSpace(record.PackageDigest)
	if err := verifyEngineBootstrapReceipt(registryPath, record, packageDigest); err != nil {
		return EngineAdmission{}, err
	}
	descriptor, err := host.Lookup(record.Host)
	if err != nil {
		return EngineAdmission{}, fmt.Errorf("UNREGISTERED_INSTALL: registry host cannot be resolved: %w", err)
	}
	runtimeFiles, err := registeredRuntimeFiles(record)
	if err != nil {
		return EngineAdmission{}, err
	}
	if root != "" {
		runtimeFiles, err = appendProjectRuntimeFiles(runtimeFiles, canonicalRoot, doc.Records, journal.Cleanup, func(other RegistryRecord) bool {
			return other.ID != record.ID && other.Scope == "project" && vcs.SamePath(other.LauncherPath, record.LauncherPath)
		})
		if err != nil {
			return EngineAdmission{}, err
		}
	}
	return EngineAdmission{LauncherPath: record.LauncherPath, RegistryPath: filepath.Clean(registryPath), RecordID: record.ID, Target: filepath.Clean(record.Target), Scope: record.Scope, Provider: descriptor.ID, PackageDigest: packageDigest, Generation: record.Generation, Lease: record.Lease, Token: record.Token, RuntimeFiles: runtimeFiles, record: record}, nil
}

type admissionCandidate struct {
	record    RegistryRecord
	exactRoot bool
}

// installedIdentities counts distinct installed packages; project bindings of
// the same installed target are one identity.
func installedIdentities(candidates []admissionCandidate) map[string]bool {
	identities := map[string]bool{}
	for _, item := range candidates {
		record := item.record
		identities[strings.Join([]string{vcs.CanonicalPath(record.Target), vcs.CanonicalPath(record.LauncherPath), record.VCSIdentity, record.PackageDigest, record.InstalledDigest, record.RuntimeDigest}, "\x00")] = true
	}
	return identities
}

func registeredRuntimeFiles(record RegistryRecord) (vcs.RuntimeFiles, error) {
	runtimeFiles := vcs.RuntimeFiles{
		Packages:         []string{record.CanonicalPaths["target"]},
		Files:            []string{record.CanonicalPaths["launcher"]},
		EmptyDirectories: []string{record.CanonicalPaths["resourceRoot"]},
	}
	if record.Scope == "project" && !record.SkipHooks {
		runtimeFiles.Files = append(runtimeFiles.Files, generatedProjectRuntimeFiles(record)...)
	}
	home, err := installHomeDir()
	if err != nil {
		return vcs.RuntimeFiles{}, err
	}
	locks, err := prompts.GateLockPaths(record.Target, record.ProjectRoot, home)
	if err != nil {
		return vcs.RuntimeFiles{}, err
	}
	for _, path := range locks {
		relative, err := filepath.Rel(record.ProjectRoot, path)
		if err == nil && settings.RuntimePath(relative) {
			continue
		}
		runtimeFiles.Files = append(runtimeFiles.Files, vcs.CanonicalPath(path))
	}
	userGates, _ := settings.GateDirs(record.ProjectRoot, home)
	runtimeFiles.ProjectLocations = []string{vcs.CanonicalPath(lifecycle.ProjectLocations(userGates))}
	return runtimeFiles, nil
}

// The installer can add entries to shared host files. Only the complete
// document it would generate from an empty file belongs to the runtime.
func generatedProjectRuntimeFiles(record RegistryRecord) []string {
	target, err := resolveInstallTarget(record.Host, record.Scope, record.ProjectRoot)
	if err != nil || !vcs.SamePath(target.targetPath, record.Target) {
		return nil
	}
	target.launcherPath = record.LauncherPath
	target.hookConfig = record.HookConfig
	adapter, _ := platformAdapterFor(target.host)
	var files []string
	addExact := func(path string, expected []byte) {
		if len(expected) == 0 {
			return
		}
		if body, err := os.ReadFile(path); err == nil && bytes.Equal(body, expected) {
			files = append(files, vcs.CanonicalPath(path))
		}
	}
	if target.managedRulePath != "" {
		if rule, err := LoadManagedRule(record.Target); err == nil {
			if generated, err := replaceManagedRuleBlock("", rule); err == nil {
				addExact(target.managedRulePath, []byte(generated))
			}
		}
	}
	var hookDocument []byte
	if target.hookConfig != "" && adapter.hook.document != nil {
		configured := map[string]any{}
		hookTarget := target
		if record.HookLauncherPath != "" {
			hookTarget.launcherPath = record.HookLauncherPath
		}
		if err := adapter.hook.document(hookTarget, configured); err == nil {
			if body, err := json.MarshalIndent(configured, "", "  "); err == nil {
				hookDocument = append(body, '\n')
			}
		}
		addExact(target.hookConfig, hookDocument)
		if adapter.hookStatePath != nil {
			if path := adapter.hookStatePath(target.hookConfig); isFile(path) {
				files = append(files, vcs.CanonicalPath(path))
			}
		}
	}
	if adapter.controlDocument != nil {
		if len(record.ControlConfigs) != 0 {
			target.controlPaths = slices.Sorted(maps.Keys(record.ControlConfigs))
		}
		for _, path := range controlConfigPaths(target) {
			var shared []byte
			if vcs.SamePath(path, target.hookConfig) {
				shared = hookDocument
			}
			if generated, err := adapter.controlDocument(target, path, shared, false); err == nil {
				addExact(path, generated)
			}
		}
	}
	return files
}

// Project installations bind their exact root; canonical global installations
// serve projects whose original engine request carries the root. The comparison
// uses the canonical paths the record was registered with, so records of other
// projects are passed over without reading the file system.
func admissionRecordRootMatch(record RegistryRecord, canonicalRoot string, explicitNamespace bool) (exactRoot, applicable bool) {
	if canonicalRoot == "" {
		return false, true
	}
	projectRoot := record.CanonicalPaths["projectRoot"]
	if record.Scope == "project" {
		return projectRoot == canonicalRoot, projectRoot == canonicalRoot
	}
	if explicitNamespace {
		// Global records serve multiple projects. The run's own request binds
		// its project root; explicit namespaces never consult ambient HOME.
		return false, true
	}
	home, err := installHomeDir()
	if err == nil && projectRoot == vcs.CanonicalPath(home) {
		return false, true
	}
	return false, false
}

func verifyEngineBootstrapReceipt(registryPath string, record RegistryRecord, packageDigest string) error {
	data, err := os.ReadFile(registryPath + ".bootstrap.json")
	if err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: registry bootstrap receipt is unavailable: %w", err)
	}
	var receipt BootstrapReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: registry bootstrap receipt is invalid: %w", err)
	}
	if !receipt.Accepted || receipt.StateCreated {
		return fmt.Errorf("UNREGISTERED_INSTALL: registry bootstrap receipt is not an accepted pre-state receipt")
	}
	for _, admitted := range receipt.Records {
		if admitted.ID == record.ID && strings.EqualFold(admitted.Status, "active") && vcs.CanonicalPath(admitted.Target) == vcs.CanonicalPath(record.Target) {
			if admitted.PackageDigest != packageDigest {
				return fmt.Errorf("UNREGISTERED_INSTALL: registry bootstrap package digest does not match admitted target")
			}
			return nil
		}

	}
	return fmt.Errorf("UNREGISTERED_INSTALL: registry bootstrap receipt does not contain admitted target %q", record.ID)
}
