package installation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/vcs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/installation/registry"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

type InstallOptions struct {
	Context context.Context `json:"-"`
	Source  string
	Host    string
	Scope   string
	Project string
	// ReleaseRoot and BinaryTarget are used by the bootstrap scripts. When
	// provided, the native installer owns release copy, backup, and executable
	// replacement in the same transaction as host installation.
	ReleaseRoot     string
	BinaryTarget    string
	RegistryPath    string
	Bootstrap       bool
	UpgradeRuns     bool
	Force           bool
	SkipHooks       bool
	ConfirmUpgrade  func(InstallUpgradeCandidate) error `json:"-"`
	OriginalUpgrade *InstallUpgradeCandidate            `json:"-"`
}

type UninstallOptions struct {
	Host         string
	Scope        string
	Project      string
	RegistryPath string
}

type InstallReport struct {
	Targets              []InstallTargetReport `json:"targets"`
	Registry             string                `json:"registry,omitempty"`
	RegistryEpoch        uint64                `json:"registryEpoch,omitempty"`
	ReceiptPath          string                `json:"receiptPath,omitempty"`
	BootstrapReceiptPath string                `json:"bootstrapReceiptPath,omitempty"`
	VCSIdentity          string                `json:"vcsIdentity,omitempty"`
	PackageDigest        string                `json:"packageDigest,omitempty"`
	UpgradeDigest        string                `json:"upgradeDigest,omitempty"`
	ReboundRuns          []InstallReboundRun   `json:"reboundRuns,omitempty"`
}

type InstallReboundRun struct {
	app.InstallationRun
	RecordID   string `json:"recordId,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
}

type InstallTargetReport struct {
	Host              string            `json:"host"`
	TargetPath        string            `json:"targetPath"`
	LauncherPath      string            `json:"launcherPath,omitempty"`
	HookConfig        string            `json:"hookConfig,omitempty"`
	ManagedRulePath   string            `json:"managedRulePath,omitempty"`
	ControlConfig     string            `json:"controlConfig,omitempty"`
	ControlDigest     string            `json:"controlDigest,omitempty"`
	ControlConfigs    map[string]string `json:"controlConfigs,omitempty"`
	ControlAction     string            `json:"controlAction,omitempty"`
	SourceRoot        string            `json:"sourceRoot,omitempty"`
	SourceDigest      string            `json:"sourceDigest,omitempty"`
	InstalledDigest   string            `json:"installedDigest,omitempty"`
	HookDigest        string            `json:"hookDigest,omitempty"`
	ManagedRuleDigest string            `json:"managedRuleDigest,omitempty"`
	ReleaseRoot       string            `json:"releaseRoot,omitempty"`
	RegistryRecordID  string            `json:"registryRecordId,omitempty"`
	RegistryEpoch     uint64            `json:"registryEpoch,omitempty"`
	UpgradeDigest     string            `json:"upgradeDigest,omitempty"`
	VCSIdentity       string            `json:"vcsIdentity,omitempty"`
	PackageDigest     string            `json:"packageDigest,omitempty"`
	SourceLstat       PathLstat         `json:"sourceLstat"`
	InstalledLstat    PathLstat         `json:"installedLstat"`
	Disjoint          map[string]string `json:"disjoint"`
	HookAction        string            `json:"hookAction,omitempty"`
	ManagedRuleAction string            `json:"managedRuleAction,omitempty"`
	Manifest          []PackageEntry    `json:"manifest,omitempty"`
	CanonicalPaths    map[string]string `json:"canonicalPaths,omitempty"`
	Smoke             string            `json:"smoke,omitempty"`
}

type BootstrapReceipt struct {
	Operation     string           `json:"operation"`
	Accepted      bool             `json:"accepted"`
	Registry      string           `json:"registry"`
	Epoch         uint64           `json:"epoch"`
	PackageDigest string           `json:"packageDigest"`
	VCSIdentity   string           `json:"vcsIdentity"`
	SourceRoot    string           `json:"sourceRoot"`
	SourceLstat   PathLstat        `json:"sourceLstat"`
	Records       []RegistryRecord `json:"records"`
	StateCreated  bool             `json:"stateCreated"`
	ObservedAt    string           `json:"observedAt"`
}

// PathLstat is the immutable filesystem identity recorded in install receipts.
// It deliberately uses Lstat-derived metadata and a canonical real path so a
// receipt cannot silently describe a symlink or a different installed object.
type PathLstat struct {
	Path     string `json:"path"`
	RealPath string `json:"realPath"`
	Mode     uint32 `json:"mode"`
	Size     int64  `json:"size"`
	Kind     string `json:"kind"`
	Digest   string `json:"digest,omitempty"`
}

type UninstallReport struct {
	Targets []InstallTargetReport `json:"targets"`
}

type installTarget struct {
	controlConfigCreated bool
	controlConfigs       map[string]bool
	controlPaths         []string
	host                 string
	scope                string
	targetPath           string
	// launcherPath is the fixed executable that host hooks use.  It is never the
	// replaceable binary inside targetPath.
	launcherPath     string
	hookLauncherPath string
	hookConfig       string
	managedRulePath  string
}

func Install(options InstallOptions) (_ InstallReport, resultErr error) {
	if strings.TrimSpace(options.Source) == "" {
		return InstallReport{}, fmt.Errorf("formal-gates source is required (--source); it must point at the package directory to install")
	}
	source := lifecycle.CleanRoot(options.Source)
	sourceAbs, err := filepath.Abs(source)
	if err != nil {
		return InstallReport{}, err
	}
	sourceAbs = filepath.Clean(sourceAbs)
	if err := assertInstallSource(sourceAbs); err != nil {
		return InstallReport{}, err
	}
	target, err := resolveInstallTarget(options.Host, options.Scope, options.Project, options.RegistryPath)
	if err != nil {
		return InstallReport{}, err
	}
	// A stable launcher is a public pointer, separate from every replaceable
	// host payload.  Release bootstrap callers can choose the documented path;
	// direct installs keep the launcher the registry names for the target.
	{
		if strings.TrimSpace(options.BinaryTarget) != "" {
			target.launcherPath = stableLauncherPath(options.BinaryTarget)
		} else {
			target.launcherPath, _ = installLauncherPath(options, target)
		}
	}
	{
		// A frozen installed artifact is allowed to bootstrap its own admission
		// record. Normal installs still require a disjoint source and target;
		// bootstrap is read-only and must not be rejected merely because the
		// stable artifact is the target being admitted.
		if !options.Bootstrap && pathOverlaps(vcs.CanonicalPath(sourceAbs), vcs.CanonicalPath(target.targetPath)) {
			return InstallReport{}, fmt.Errorf("install source %s overlaps target %s", sourceAbs, target.targetPath)
		}
		if !options.Bootstrap && pathOverlaps(vcs.CanonicalPath(sourceAbs), vcs.CanonicalPath(target.launcherPath)) {
			return InstallReport{}, fmt.Errorf("install source %s overlaps stable launcher %s", sourceAbs, target.launcherPath)
		}
	}
	if strings.TrimSpace(options.ReleaseRoot) != "" {
		// Resolve the documented relative option against the process working
		// directory before comparing it with the source.  Comparing an absolute
		// source with a raw relative release path lets `releaseRoot=./release`
		// slip through and makes the copy walk recurse into its own temp tree.
		releaseAbs, absErr := filepath.Abs(options.ReleaseRoot)
		if absErr != nil {
			return InstallReport{}, absErr
		}
		if !options.Bootstrap && pathOverlaps(vcs.CanonicalPath(sourceAbs), vcs.CanonicalPath(releaseAbs)) {
			return InstallReport{}, fmt.Errorf("install source %s overlaps release root %s", sourceAbs, filepath.Clean(releaseAbs))
		}
		if strings.TrimSpace(options.BinaryTarget) != "" {
			binaryAbs, binaryErr := filepath.Abs(options.BinaryTarget)
			if binaryErr != nil {
				return InstallReport{}, binaryErr
			}
			if pathOverlaps(vcs.CanonicalPath(releaseAbs), vcs.CanonicalPath(binaryAbs)) {
				return InstallReport{}, fmt.Errorf("release root %s overlaps binary target %s", filepath.Clean(releaseAbs), filepath.Clean(binaryAbs))
			}
		}
	}
	registryPath := installRegistryPath(options)
	{
		record := installRegistryRecord(target, options)
		namespaces := map[string]string{
			"sourceRoot": vcs.CanonicalPath(sourceAbs),
		}
		for name, path := range record.CanonicalPaths {
			// Global projectRoot identifies the profile, not a write destination.
			if record.Scope == "global" && name == "projectRoot" {
				continue
			}
			namespaces[name] = path
		}
		if registryPath != "" {
			namespaces["registry"] = vcs.CanonicalPath(registryPath)
		}
		if strings.TrimSpace(options.ReleaseRoot) != "" {
			namespaces["releaseRoot"] = vcs.CanonicalPath(options.ReleaseRoot)
		}
		if !options.Bootstrap {
			if err := validateCanonicalNamespaceRelations(namespaces, "install"); err != nil {
				return InstallReport{}, err
			}
		}
	}
	sourcePackage, err := validateInstallPackage(sourceAbs)
	if err != nil {
		return InstallReport{}, fmt.Errorf("formal-gates source failed complete package validation: %w", err)
	}
	manifestDoc, err := loadPackageManifest(sourceAbs)
	if err != nil {
		return InstallReport{}, err
	}
	if unregistered := unregisteredManifestInstallHosts(manifestDoc.Hosts, []installTarget{target}); len(unregistered) > 0 {
		return InstallReport{}, fmt.Errorf("formal-gates manifest does not register %q as an installable host target (support \"host-target\"); refusing the unknown install target", unregistered[0])
	}
	if options.Bootstrap {
		return bootstrapInstall(options, target, sourcePackage, registryPath)
	}
	rule, err := LoadManagedRule(sourceAbs)
	if err != nil {
		return InstallReport{}, err
	}
	vcsIdentity := SourceVCSIdentity(sourceAbs, sourcePackage.Digest)
	report := InstallReport{VCSIdentity: vcsIdentity, PackageDigest: sourcePackage.Digest}
	report.Registry = filepath.ToSlash(registryPath)
	if registryPath != "" {
		report.ReceiptPath = filepath.ToSlash(registryPath + ".install.json")
	}
	var registryUnlock func()
	var previousRegistry RegistryDocument
	if registryPath != "" {
		unlock, releaseRegistry, recovered, err := lockOuterTransaction(registryPath, "")
		if err != nil {
			return InstallReport{}, err
		}
		defer unlock()
		registryUnlock = releaseRegistry
		defer func() {
			if registryUnlock != nil {
				registryUnlock()
			}
		}()
		if recovered.uninstalled {
			defer func() { resultErr = errors.Join(resultErr, retireUnusedInstallLocks(registryPath)) }()
		}
		operation, err := installOperationOptions(options, registryPath, sourceAbs)
		if err != nil {
			return InstallReport{}, err
		}
		if options.OriginalUpgrade == nil && recovered.options != nil && reflect.DeepEqual(*recovered.options, operation) &&
			recovered.report.PackageDigest == sourcePackage.Digest {
			for _, installed := range recovered.report.Targets {
				if vcs.SamePath(installed.TargetPath, target.targetPath) && vcs.SamePath(installed.LauncherPath, target.launcherPath) &&
					vcs.SamePath(installed.SourceRoot, sourceAbs) && vcs.SamePath(installed.ReleaseRoot, options.ReleaseRoot) {
					recovered.report.Targets = []InstallTargetReport{installed}
					return *recovered.report, nil
				}
			}
		}
		if options.OriginalUpgrade != nil {
			completed, err := completedInstallUpgrade(*options.OriginalUpgrade)
			if err != nil {
				return InstallReport{}, err
			}
			if completed != nil {
				return *completed, nil
			}
		}

		// Validate the existing bridge before changing any host target.  A
		// malformed registry is an unregistered install, not a reason to leave
		// a partially installed runtime behind.
		var loadErr error
		if previousRegistry, loadErr = LoadRegistry(registryPath); loadErr != nil && !os.IsNotExist(loadErr) {
			return InstallReport{}, fmt.Errorf("registry admission bridge is unavailable: %w", loadErr)
		}
	}

	for _, record := range previousRegistry.Records {
		if strings.EqualFold(record.Status, "active") && record.Host == target.host && record.Scope == target.scope && vcs.SamePath(record.Target, target.targetPath) {
			target.hookLauncherPath = record.HookLauncherPath
			break
		}
	}
	launcherDigest, err := packageLauncherDigest(sourcePackage.Entries)
	if err != nil {
		return InstallReport{}, err
	}
	launcherBefore, err := installedLauncherDigest(target.launcherPath)
	if err != nil {
		return InstallReport{}, err
	}
	replaceLauncher := launcherBefore != launcherDigest
	upgradeCandidate, err := prepareInstallRuns(options, target, replaceLauncher, registryPath, sourcePackage)
	if err != nil {
		return InstallReport{}, err
	}

	var upgradeRuns []app.InstallationRun
	if upgradeCandidate != nil {
		upgradeRuns = upgradeCandidate.Runs
		report.UpgradeDigest, err = upgradeCandidate.digest()
		if err != nil {
			return InstallReport{}, err
		}
	}

	var current PackageReceiptReport
	if exists(target.targetPath) {
		current, err = PackageReceipt(target.targetPath)
		if err != nil {
			return InstallReport{}, err
		}
	}
	preserved, err := preservedInstallPrompts(registryPath, current, sourcePackage)
	if err != nil {
		return InstallReport{}, err
	}
	hookFiles, err := installHookPayload(target, sourcePackage, current, previousRegistry.Records, options.SkipHooks)
	if err != nil {
		return InstallReport{}, err
	}
	outerPath, outer, err := beginOuterTransaction("install", registryPath, target.targetPath)
	if err != nil {
		return InstallReport{}, err
	}
	transactionRoot := outer.TransactionRoot
	journaled := false
	defer func() {
		if !journaled {
			_ = os.RemoveAll(transactionRoot)
		}
	}()
	outer.VCSIdentity = vcsIdentity
	outer.PackageDigest = sourcePackage.Digest
	{
		outer.InstalledTarget = vcs.CanonicalPath(target.targetPath)
	}
	if registryPath != "" {
		if existing, loadErr := loadRegistryForCommit(registryPath); loadErr == nil {
			outer.Generation = existing.Epoch + 1
		}
	}
	normalizeInstallCredentials(&outer.Generation, &outer.Lease, &outer.Token)
	outer.Receipt, err = snapshotOuterFile(filepath.FromSlash(report.ReceiptPath), filepath.Join(transactionRoot, "install-receipt.before"))
	if err != nil {
		return InstallReport{}, err
	}
	if registryPath != "" {
		bootstrapSnapshot, snapErr := snapshotOuterFile(registryPath+".bootstrap.json", filepath.Join(transactionRoot, "bootstrap-receipt.before"))
		if snapErr != nil {
			return InstallReport{}, snapErr
		}
		outer.Receipts = append(outer.Receipts, bootstrapSnapshot)
	}
	{
		if !options.SkipHooks {
			target.controlPaths = controlConfigPaths(target)
		}
		snapshot, err := snapshotTargetFiles(target, filepath.Join(transactionRoot, "target"))
		if err != nil {
			return InstallReport{}, err
		}
		resource := installRegistryRecord(target, options).ResourceRoot
		snapshot.ResourcePath, snapshot.ResourceExisted = resource, exists(resource)
		outer.Targets = append(outer.Targets, snapshot)
	}
	var releaseBackup installTreeBackup
	if strings.TrimSpace(options.ReleaseRoot) != "" {
		releaseBackup, err = snapshotInstallTree(options.ReleaseRoot, filepath.Join(transactionRoot, "release"))
		if err != nil {
			return InstallReport{}, err
		}
		outer.Release = outerTreeFromBackup(releaseBackup)
	}
	outer.Binary, err = snapshotOuterFile(target.launcherPath, filepath.Join(transactionRoot, "binary.before"))
	if err != nil {
		return InstallReport{}, err
	}
	if outer.Binary.Kind == "regular" {
		backupDigest, err := fileDigest(outer.Binary.Backup)
		if err != nil {
			return InstallReport{}, err
		}
		if backupDigest != launcherBefore {
			return InstallReport{}, installPublicationConflict{outer.Binary.Path}
		}
	} else if launcherBefore != "" {
		return InstallReport{}, installPublicationConflict{outer.Binary.Path}
	}
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return InstallReport{}, err
	}
	journaled = true
	rollbackAll := func(cause error) error {
		if restoreErr := discardPreparedInstall(outerPath, outer); restoreErr != nil {
			cause = fmt.Errorf("%w (rollback failed: %v)", cause, restoreErr)
		}
		return outerJournalFailure(outerPath, outer, cause)
	}
	if err := installFault("journal-boundary"); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if err := installFault("intent"); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if err := installFault("registry"); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	staged := make([]stagedInstallTree, 0, 2)
	defer func() {
		releaseInstallTrees(staged)
		for _, candidate := range staged {
			_ = os.RemoveAll(candidate.Temp)
		}
	}()
	if strings.TrimSpace(options.ReleaseRoot) != "" {
		candidate := newStagedInstallTree(sourceAbs, options.ReleaseRoot, false)
		candidate.Retired = retiredInstallTreePath(candidate.Destination, outer.Token)
		if exists(candidate.Retired) || exists(candidate.Retired+".exe") {
			return InstallReport{}, rollbackAll(fmt.Errorf("install retirement path already exists: %s", candidate.Retired))
		}
		outer.Staged = append(outer.Staged, candidate.Temp, candidate.Retired, candidate.Retired+".exe")
		outer.Phase = "prepared"
		if err := persistOuterJournal(outerPath, outer); err != nil {
			return InstallReport{}, rollbackAll(err)
		}
		candidate, prepareErr := prepareInstallTree(candidate, sourcePackage)
		if prepareErr != nil {
			return InstallReport{}, rollbackAll(prepareErr)
		}
		staged = append(staged, candidate)
	}
	{
		candidate := newStagedInstallTree(sourceAbs, target.targetPath, true)
		candidate.Retired = retiredInstallTreePath(candidate.Destination, outer.Token)
		if exists(candidate.Retired) || exists(candidate.Retired+".exe") {
			return InstallReport{}, rollbackAll(fmt.Errorf("install retirement path already exists: %s", candidate.Retired))
		}
		outer.Staged = append(outer.Staged, candidate.Temp, candidate.Retired, candidate.Retired+".exe")
		if err := persistOuterJournal(outerPath, outer); err != nil {
			return InstallReport{}, rollbackAll(err)
		}
		candidate, prepareErr := prepareInstallTree(candidate, sourcePackage)
		if prepareErr != nil {
			return InstallReport{}, rollbackAll(prepareErr)
		}
		candidate, prepareErr = preserveStagedPrompts(candidate, preserved)
		if prepareErr != nil {
			_ = os.RemoveAll(candidate.Temp)
			return InstallReport{}, rollbackAll(prepareErr)
		}
		staged = append(staged, candidate)
	}
	outer.Phase = "prepared"
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if err := installFault("prepared"); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if registryUnlock != nil {
		registryUnlock()
		registryUnlock = nil
	}
	if err := waitForInstallTrees(options, staged, upgradeRuns); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if registryPath != "" {
		registryUnlock, err = acquireRegistryLock(registryPath)
		if err != nil {
			return InstallReport{}, rollbackAll(err)
		}
		currentRuns, err := collectInstallRuns(options, target, replaceLauncher, registryPath)
		if err != nil {
			return InstallReport{}, rollbackAll(err)
		}
		if upgradeCandidate != nil {
			currentPackage, err := validateInstallPackage(sourceAbs)
			if err != nil {
				return InstallReport{}, rollbackAll(err)
			}
			current, err := installUpgradeCandidate(options, target, registryPath, currentPackage, currentRuns)
			if err != nil {
				return InstallReport{}, rollbackAll(err)
			}
			if err := upgradeCandidate.Match(current); err != nil {
				return InstallReport{}, rollbackAll(err)
			}
		} else if len(currentRuns) != 0 {
			return InstallReport{}, rollbackAll(installRunRefusal(currentRuns))
		}
	}
	outer.Registry, err = snapshotOuterFile(registryPath, filepath.Join(transactionRoot, "registry.before"))
	if err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	savedOptions, err := installOperationOptions(options, registryPath, sourceAbs)
	if err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	outer.PreparedInstall = &preparedInstall{
		Options: savedOptions, Trees: staged, Manifest: sourcePackage.Entries,
		SourceLstat: pathLstat(sourceAbs), Report: report, HookLauncherPath: target.hookLauncherPath,
	}
	if err := outer.prepareHostFiles(target, staged[len(staged)-1].Temp, rule, hookFiles); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if err := outer.prepareInstallRegistry(target, replaceLauncher, upgradeRuns); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	if options.Context != nil {
		if err := options.Context.Err(); err != nil {
			return InstallReport{}, rollbackAll(err)
		}
	}
	outer.Phase = registry.Switching
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return InstallReport{}, rollbackAll(err)
	}
	return completePreparedInstall(outerPath, &outer)
}

func Uninstall(options UninstallOptions) (_ UninstallReport, resultErr error) {
	target, err := resolveInstallTarget(options.Host, options.Scope, options.Project, options.RegistryPath)
	if err != nil {
		return UninstallReport{}, err
	}
	registryPath := installRegistryPath(InstallOptions{Host: options.Host, Scope: options.Scope, Project: options.Project, RegistryPath: options.RegistryPath})
	var unlock func()
	retireLocks := false
	var activeRegistryRecords []RegistryRecord
	if registryPath != "" {
		var releaseRegistry func()
		var recovered installRecovery
		unlock, releaseRegistry, recovered, err = lockOuterTransaction(registryPath, target.targetPath)
		retireLocks = recovered.uninstalled
		if err != nil {
			return UninstallReport{}, err
		}
		defer unlock()
		defer releaseRegistry()
		defer func() {
			if retireLocks {
				resultErr = errors.Join(resultErr, retireUnusedInstallLocks(registryPath))
			}
		}()

		// Resolve the launcher only after taking both locks.  Otherwise a
		// concurrent install can change the registry between this lookup and the
		// uninstall transaction, leaving hooks and the registry describing
		// different generations.
		if doc, loadErr := LoadRegistry(registryPath); loadErr == nil {
			activeRegistryRecords = append([]RegistryRecord(nil), doc.Records...)
			{
				for _, record := range doc.Records {
					if vcs.SamePath(record.Target, target.targetPath) && strings.TrimSpace(record.LauncherPath) != "" {
						target.launcherPath = record.LauncherPath
						target.hookLauncherPath = record.HookLauncherPath
						target.controlConfigCreated = record.ControlConfigCreated
						target.controlConfigs = record.ControlConfigs
						if len(record.ControlConfigs) != 0 {
							target.controlPaths = slices.Sorted(maps.Keys(record.ControlConfigs))
						}
					}
				}
			}
		} else if !os.IsNotExist(loadErr) {
			return UninstallReport{}, fmt.Errorf("registry admission bridge is unavailable: %w", loadErr)
		}
	}
	if err := checkInstallRuns(InstallOptions{Host: options.Host, Scope: options.Scope, Project: options.Project}, target, registryPath); err != nil {
		return UninstallReport{}, err
	}

	remaining := []RegistryRecord{}
	selected := []RegistryRecord{}
	sharedRelease, sharedBinary, sharedResource := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, record := range activeRegistryRecords {
		if vcs.SamePath(record.Target, target.targetPath) {
			selected = append(selected, record)
			continue
		}
		remaining = append(remaining, record)
		if strings.EqualFold(record.Status, "active") {
			sharedRelease[vcs.CanonicalPath(record.ReleaseRoot)] = true
			sharedBinary[vcs.CanonicalPath(record.LauncherPath)] = true
			if record.HookLauncherPath != "" {
				sharedBinary[vcs.CanonicalPath(record.HookLauncherPath)] = true
			}
			sharedResource[vcs.CanonicalPath(record.ResourceRoot)] = true
		}
	}
	// Retain the original project location before removing its installation
	// record. The engine state remains authoritative after uninstall.
	if len(selected) != 0 {
		home, err := installHomeDir()
		if err != nil {
			return UninstallReport{}, err
		}
		userGates, _ := settings.GateDirs(home, home)
		for _, record := range selected {
			if !validRegistryRecord(record) {
				continue
			}
			if _, err := os.Stat(filepath.Join(record.ProjectRoot, ".gates", "engine")); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return UninstallReport{}, err
			}
			if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), record.ProjectRoot); err != nil {
				return UninstallReport{}, err
			}
		}
	}
	outerPath, outer, err := beginOuterTransaction("uninstall", registryPath, target.targetPath)
	if err != nil {
		return UninstallReport{}, err
	}
	transactionRoot := outer.TransactionRoot
	journaled := false
	defer func() {
		if !journaled {
			_ = os.RemoveAll(transactionRoot)
		}
	}()
	{
		outer.InstalledTarget = vcs.CanonicalPath(target.targetPath)
	}
	if doc, loadErr := LoadRegistry(registryPath); loadErr == nil {
		outer.Generation = doc.Epoch
		for _, record := range doc.Records {
			if vcs.CanonicalPath(record.Target) == outer.InstalledTarget {
				outer.Generation, outer.Lease, outer.Token = record.Generation, record.Lease, record.Token
				outer.VCSIdentity, outer.PackageDigest = record.VCSIdentity, record.PackageDigest
				break
			}
		}
	}
	if outer.Generation == 0 {
		outer.Generation = 1
	}
	outer.Registry, err = snapshotOuterFile(registryPath, filepath.Join(transactionRoot, "registry.before"))
	if err != nil {
		return UninstallReport{}, err
	}
	{
		target.controlPaths = controlConfigPaths(target)
		snapshot, err := snapshotTargetFiles(target, filepath.Join(transactionRoot, "target"))
		if err != nil {
			return UninstallReport{}, err
		}
		outer.Targets = append(outer.Targets, snapshot)
	}
	seen := map[string]bool{}
	for index, record := range selected {
		backupRoot := filepath.Join(transactionRoot, fmt.Sprintf("owned-%d", index))
		if record.ReleaseRoot != "" && !sharedRelease[vcs.CanonicalPath(record.ReleaseRoot)] && !seen[vcs.CanonicalPath(record.ReleaseRoot)] {
			tree, err := snapshotInstallTree(record.ReleaseRoot, filepath.Join(backupRoot, "release"))
			if err != nil {
				return UninstallReport{}, err
			}
			outer.Release = outerTreeFromBackup(tree)
			seen[vcs.CanonicalPath(record.ReleaseRoot)] = true
		}
		if record.LauncherPath != "" && !sharedBinary[vcs.CanonicalPath(record.LauncherPath)] && !seen[vcs.CanonicalPath(record.LauncherPath)] {
			outer.Binary, err = snapshotOuterFile(record.LauncherPath, filepath.Join(backupRoot, "launcher"))
			if err != nil {
				return UninstallReport{}, err
			}
			seen[vcs.CanonicalPath(record.LauncherPath)] = true
		}
		if record.ResourceRoot != "" && !sharedResource[vcs.CanonicalPath(record.ResourceRoot)] && !seen[vcs.CanonicalPath(record.ResourceRoot)] {
			entries, err := os.ReadDir(record.ResourceRoot)
			if err != nil && !os.IsNotExist(err) {
				return UninstallReport{}, err
			}
			if err == nil && len(entries) == 0 {
				info, err := os.Stat(record.ResourceRoot)
				if err != nil {
					return UninstallReport{}, err
				}
				outer.Targets[0].ResourcePath, outer.Targets[0].ResourceExisted, outer.Targets[0].ResourceMode = record.ResourceRoot, true, uint32(info.Mode().Perm())
			}
			seen[vcs.CanonicalPath(record.ResourceRoot)] = true
		}
	}
	for index, record := range selected {
		shared := false
		for _, other := range remaining {
			if vcs.CanonicalPath(record.StateRoot) == vcs.CanonicalPath(other.StateRoot) {
				shared = true
				break
			}
		}
		if record.StateRoot == "" || shared {
			continue
		}
		lock, err := snapshotOuterFile(settings.ProjectPath(record.ProjectRoot)+".lock", filepath.Join(transactionRoot, fmt.Sprintf("settings-lock-%d", index)))
		if err != nil {
			return UninstallReport{}, err
		}
		outer.Receipts = append(outer.Receipts, lock)
	}
	if len(remaining) == 0 {
		home, err := installHomeDir()
		if err != nil {
			return UninstallReport{}, err
		}
		lock, err := snapshotOuterFile(settings.UserPath(home)+".lock", filepath.Join(transactionRoot, "user-settings-lock"))
		if err != nil {
			return UninstallReport{}, err
		}
		outer.Receipts = append(outer.Receipts, lock)
		for index, suffix := range []string{".install.json", ".bootstrap.json", ".admission.json", ".transaction.json.receipt.json", ".transaction.json.failure.json"} {
			receipt, err := snapshotOuterFile(registryPath+suffix, filepath.Join(transactionRoot, fmt.Sprintf("receipt-%d", index)))
			if err != nil {
				return UninstallReport{}, err
			}
			outer.Receipts = append(outer.Receipts, receipt)
		}
	}
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return UninstallReport{}, err
	}
	journaled = true
	rollback := func(cause error) error {
		if restoreErr := restoreOuterJournal(outerPath, outer, false); restoreErr != nil {
			cause = fmt.Errorf("%w (rollback failed: %v)", cause, restoreErr)
		}
		return outerJournalFailure(outerPath, outer, cause)
	}
	if err := installFault("intent"); err != nil {
		return UninstallReport{}, rollback(err)
	}
	report := UninstallReport{}
	{
		if err := os.RemoveAll(target.targetPath); err != nil {
			return UninstallReport{}, rollback(err)
		}
		report.Targets = append(report.Targets, installTargetReport(target))
	}
	outer.Phase = "switched"
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return UninstallReport{}, rollback(err)
	}
	if err := installFault("switched"); err != nil {
		return UninstallReport{}, rollback(err)
	}
	if err := installFault("post-switch-smoke"); err != nil {
		return UninstallReport{}, rollback(err)
	}
	{
		if target.managedRulePath != "" {
			if err := installFault("managed-rule"); err != nil {
				return UninstallReport{}, rollback(err)
			}
			if !managedRuleSharedByActiveInstall(target.managedRulePath, []installTarget{target}, activeRegistryRecords) {
				if err := removeManagedRuleFile(target.managedRulePath); err != nil {
					return UninstallReport{}, rollback(err)
				}
			}
		}
		if err := installFault("hook"); err != nil {
			return UninstallReport{}, rollback(err)
		}
		if _, err := configureControlServer(target, true); err != nil {
			return UninstallReport{}, rollback(err)
		}
		if err := removeInstallHooks(target); err != nil {
			return UninstallReport{}, rollback(err)
		}
	}
	if outer.Release.Path != "" {
		if err := os.RemoveAll(outer.Release.Path); err != nil {
			return UninstallReport{}, rollback(err)
		}
	}
	if outer.Binary.Path != "" {
		if err := retireOuterBinary(outerPath, &outer); err != nil {
			return UninstallReport{}, rollback(err)
		}
	}
	if path := outer.Targets[0].ResourcePath; path != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return UninstallReport{}, rollback(err)
		}
	}

	for _, receipt := range outer.Receipts {
		if err := os.Remove(receipt.Path); err != nil && !os.IsNotExist(err) {
			return UninstallReport{}, rollback(err)
		}
	}
	if err := installFault("registry-commit"); err != nil {
		return UninstallReport{}, rollback(err)
	}
	if registryPath != "" {
		if doc, loadErr := LoadRegistry(registryPath); loadErr == nil {
			doc.Records = remaining
			if _, err := commitRegistryRecordsUnlocked(registryPath, doc, remaining); err != nil {
				return UninstallReport{}, rollback(fmt.Errorf("uninstall registry bridge update failed: %w", err))
			}
			if len(remaining) == 0 {
				if err := os.Remove(registryPath); err != nil && !os.IsNotExist(err) {
					return UninstallReport{}, rollback(err)
				}
			}
		} else if !os.IsNotExist(loadErr) {
			return UninstallReport{}, rollback(fmt.Errorf("uninstall registry bridge unavailable: %w", loadErr))
		}
	}

	outer.Phase = "registry-committed"
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return UninstallReport{}, rollback(err)
	}
	outer.Phase = "committed"
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return UninstallReport{}, rollback(err)
	}
	if err := cleanupOuterJournal(outerPath, outer); err != nil {
		return report, err
	}
	retireLocks = len(remaining) == 0
	return report, nil
}

// managedRuleSharedByActiveInstall keeps a shared project instruction file
// until every active host installation that owns that path is removed. Codex,
// DeepSeek Harness, and ZCode can share project-level AGENTS.md; uninstalling
// one must not erase another installed host's managed block.
func managedRuleSharedByActiveInstall(path string, removing []installTarget, records []RegistryRecord) bool {
	want := vcs.CanonicalPath(path)
	removingTargets := map[string]bool{}
	for _, target := range removing {
		removingTargets[vcs.CanonicalPath(target.targetPath)] = true
	}
	for _, record := range records {
		if !strings.EqualFold(strings.TrimSpace(record.Status), "active") || removingTargets[vcs.CanonicalPath(record.Target)] {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(record.Scope), "project") {
			descriptor, err := host.Lookup(record.Host)
			if err != nil || descriptor.Paths.ProjectManaged == "" || record.ProjectRoot == "" {
				continue
			}
			managed := filepath.Join(record.ProjectRoot, filepath.FromSlash(descriptor.Paths.ProjectManaged))
			if vcs.CanonicalPath(managed) == want {
				return true
			}
		}
	}
	return false
}

// installTreeBackup is the outer install transaction's undo record.  The
// outer coordinator protects every target; this record lets it undo already
// switched trees when a later host, launcher, config, registry, or receipt
// commit fails.
type installTreeBackup struct {
	path    string
	backup  string
	existed bool
}

func snapshotInstallTree(path, backup string) (installTreeBackup, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return installTreeBackup{}, err
	}
	state := installTreeBackup{path: filepath.Clean(path), backup: filepath.Clean(backup)}
	info, err := os.Lstat(state.path)
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return state, fmt.Errorf("cannot back up non-directory install target: %s", state.path)
	}
	state.existed = true
	if err := copyTreeForBackup(state.path, state.backup); err != nil {
		return installTreeBackup{}, err
	}
	return state, nil
}

func installRegistryRecord(target installTarget, options InstallOptions) RegistryRecord {
	projectRoot := options.Project
	if strings.EqualFold(options.Scope, "global") {
		projectRoot, _ = installHomeDir()
	}
	projectRoot = absPath(projectRoot)
	stateRoot := filepath.Join(projectRoot, ".gates")
	resourceRoot := filepath.Join(projectRoot, ".formal-gates-resources")
	releaseRoot := ""
	if strings.TrimSpace(options.ReleaseRoot) != "" {
		releaseRoot = vcs.CanonicalPath(options.ReleaseRoot)
	}
	canonical := map[string]string{
		"target":         vcs.CanonicalPath(target.targetPath),
		"launcher":       vcs.CanonicalPath(target.launcherPath),
		"projectRoot":    vcs.CanonicalPath(projectRoot),
		"stateRoot":      vcs.CanonicalPath(stateRoot),
		"resourceRoot":   vcs.CanonicalPath(resourceRoot),
		"runtimeSibling": vcs.CanonicalPath(filepath.Dir(target.targetPath)),
	}
	if target.hookConfig != "" {
		canonical["hookConfig"] = vcs.CanonicalPath(target.hookConfig)
	}
	if releaseRoot != "" {
		canonical["releaseRoot"] = releaseRoot
	}
	identity := sha256.Sum256([]byte(vcs.CanonicalPath(target.targetPath)))
	return RegistryRecord{
		ID:             fmt.Sprintf("%s-%s-%x", target.host, strings.ToLower(options.Scope), identity[:6]),
		Target:         target.targetPath,
		LauncherPath:   target.launcherPath,
		Scope:          strings.ToLower(options.Scope),
		Host:           target.host,
		HookConfig:     target.hookConfig,
		SkipHooks:      options.SkipHooks,
		ProjectRoot:    projectRoot,
		StateRoot:      stateRoot,
		ResourceRoot:   resourceRoot,
		RuntimeSibling: filepath.Dir(target.targetPath),
		ReleaseRoot:    releaseRoot,
		CanonicalPaths: canonical,
		Status:         "active",
	}
}

func installRegistryPath(options InstallOptions) string {
	if path := strings.TrimSpace(options.RegistryPath); path != "" {
		return absPath(path)
	}
	if home, err := installHomeDir(); err == nil {
		return homeRegistryPath(home)
	}
	return ""
}

// homeRegistryPath is the installation registry of one user home.
func homeRegistryPath(home string) string {
	return filepath.Join(home, ".formal-gates", "registry.json")
}

// ResolveInstallLauncher reports the same launcher the native transaction
// accepts for the selected target.
func ResolveInstallLauncher(options InstallOptions) (string, error) {
	target, err := resolveInstallTarget(options.Host, options.Scope, options.Project, options.RegistryPath)
	if err != nil {
		return "", err
	}
	launcher, _ := installLauncherPath(options, target)
	return launcher, nil
}

// installLauncherPath resolves the stable launcher that maintains target. The
// registry is the only source for an installed launcher: a registered target
// keeps the launcher its active record names, and a new target installed
// through an already registered launcher shares that launcher. Only an
// installation without a registered launcher uses the documented default.
func installLauncherPath(options InstallOptions, target installTarget) (string, *RegistryRecord) {
	if document, err := LoadRegistry(installRegistryPath(options)); err == nil {
		invoked := ""
		for _, record := range document.Records {
			if !strings.EqualFold(record.Status, "active") || !validRegistryRecord(record) {
				continue
			}
			if vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(target.targetPath) {
				return stableLauncherPath(record.LauncherPath), &record
			}
			if invoked == "" && launcherInvocationMatches(record.LauncherPath) {
				invoked = stableLauncherPath(record.LauncherPath)
			}
		}
		if invoked != "" {
			return invoked, nil
		}
	}
	return defaultStableLauncherPath(options), nil
}

// defaultStableLauncherPath is the documented launcher for a first
// installation. It follows an explicit HOME together with the registry.
// Windows without HOME uses LOCALAPPDATA when available; other environments
// use the resolved home directory.
func defaultStableLauncherPath(options InstallOptions) string {
	if runtime.GOOS == "windows" {
		if strings.TrimSpace(os.Getenv("HOME")) != "" {
			home, err := installHomeDir()
			if err != nil {
				return stableLauncherPath(filepath.Join(".local", "bin", NativeBinaryName()))
			}
			return stableLauncherPath(filepath.Join(home, ".local", "bin", NativeBinaryName()))
		}
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return stableLauncherPath(filepath.Join(local, "formal-gates", "bin", NativeBinaryName()))
		}
	}
	home, err := installHomeDir()
	if err != nil {
		return stableLauncherPath(filepath.Join(".local", "bin", NativeBinaryName()))
	}
	return stableLauncherPath(filepath.Join(home, ".local", "bin", NativeBinaryName()))
}

// Keep the public launcher path lexical. Resolving an existing symlink here
// would make an upgrade overwrite the old release instead of replacing the
// stable pointer itself.
func stableLauncherPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	abs = filepath.Clean(abs)
	// Resolve aliases in the existing parent only. The final component is the
	// public stable pointer and must not be resolved when it is already a
	// symlink to an older release.
	current := filepath.Dir(abs)
	for {
		if resolved, resolveErr := filepath.EvalSymlinks(current); resolveErr == nil {
			rel, relErr := filepath.Rel(current, abs)
			if relErr == nil {
				return filepath.Clean(filepath.Join(resolved, rel))
			}
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return abs
}

func launcherInvocationMatches(expected string) bool {
	expected = stableLauncherPath(expected)
	if argument := strings.TrimSpace(os.Args[0]); argument != "" && stableLauncherPath(argument) == expected {
		return true
	}
	executable, err := os.Executable()
	return err == nil && stableLauncherPath(executable) == expected
}

// RequireInstallLauncher admits stable-launcher maintenance and upgrades
// from the source package's actual binary. Bootstrap requires the launcher.
func RequireInstallLauncher(options InstallOptions) error {
	registered := defaultStableLauncherPath(options)
	var record *RegistryRecord
	if target, err := resolveInstallTarget(options.Host, options.Scope, options.Project, options.RegistryPath); err == nil {
		registered, record = installLauncherPath(options, target)
	}
	expected := registered
	if strings.TrimSpace(options.BinaryTarget) != "" {
		expected = stableLauncherPath(options.BinaryTarget)
	}
	// The registered launcher and, for a first installation, the documented
	// default are the launchers a transaction may publish without admission.
	sameRegistered := vcs.CanonicalPath(expected) == vcs.CanonicalPath(registered)
	documented := sameRegistered ||
		vcs.CanonicalPath(expected) == vcs.CanonicalPath(defaultStableLauncherPath(options))
	if !launcherInvocationMatches(expected) {
		executable, executableErr := os.Executable()
		launcher, launcherErr := os.Stat(expected)
		localUpgrade := sameRegistered && record != nil && record.ReleaseRoot == "" && validAdmissionRegistryRecord(*record)
		if options.Bootstrap || !options.Force || (strings.TrimSpace(options.ReleaseRoot) == "" && !localUpgrade) ||
			strings.TrimSpace(options.BinaryTarget) == "" || !documented ||
			executableErr != nil || stableLauncherPath(executable) != stableLauncherPath(filepath.Join(options.Source, "bin", NativeBinaryName())) ||
			launcherErr != nil || !launcher.Mode().IsRegular() {
			return fmt.Errorf("UNREGISTERED_INSTALL: install maintenance must run through stable launcher %s", expected)
		}
	}
	// An explicit transaction launcher other than the registered or default
	// one must already be admitted. This keeps a plain candidate executable
	// from selecting itself as a new stable launcher (the portable-canary
	// fence), while preserving first install at the documented default
	// launcher and maintenance through an existing custom launcher.
	if strings.TrimSpace(options.BinaryTarget) != "" && !documented {
		registry := installRegistryPath(options)
		doc, loadErr := LoadRegistry(registry)
		admitted := false
		if loadErr == nil {
			for _, record := range doc.Records {
				if strings.EqualFold(record.Status, "active") && validRegistryRecord(record) &&
					vcs.CanonicalPath(record.LauncherPath) == vcs.CanonicalPath(expected) {
					admitted = true
					break
				}
			}
		} else if !os.IsNotExist(loadErr) {
			return fmt.Errorf("UNREGISTERED_INSTALL: cannot verify transaction launcher admission: %w", loadErr)
		}
		if !admitted {
			return fmt.Errorf("UNREGISTERED_INSTALL: transaction launcher %s is not registered; invoke the documented install through the stable launcher %s", expected, registered)
		}
	}
	return nil
}

func RequireUninstallLauncher(options UninstallOptions) error {
	registry := installRegistryPath(InstallOptions{Host: options.Host, Scope: options.Scope, Project: options.Project, RegistryPath: options.RegistryPath})
	doc, err := LoadRegistry(registry)
	if err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: uninstall requires the shared registry: %w", err)
	}
	target, err := resolveInstallTarget(options.Host, options.Scope, options.Project, registry)
	if err != nil {
		return err
	}
	{
		for _, record := range doc.Records {
			if vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(target.targetPath) && launcherInvocationMatches(record.LauncherPath) {
				return nil
			}
		}
	}
	return fmt.Errorf("UNREGISTERED_INSTALL: uninstall maintenance must run through the registered stable launcher")
}

func bootstrapInstall(options InstallOptions, target installTarget, source PackageReceiptReport, registryPath string) (_ InstallReport, resultErr error) {
	if registryPath == "" {
		return InstallReport{}, fmt.Errorf("bootstrap requires a registry path for the selected scope")
	}
	unlock, releaseRegistry, recovered, err := lockOuterTransaction(registryPath, "")
	if err != nil {
		return InstallReport{}, err
	}
	defer unlock()
	defer releaseRegistry()
	if recovered.uninstalled {
		defer func() { resultErr = errors.Join(resultErr, retireUnusedInstallLocks(registryPath)) }()
	}

	existingRegistry, existingRegistryErr := LoadRegistry(registryPath)
	if existingRegistryErr != nil && !os.IsNotExist(existingRegistryErr) {
		return InstallReport{}, existingRegistryErr
	}
	if existingRegistryErr == nil && len(retireGlobalInvocationRecords(existingRegistry.Records, target, options, nil)) != len(existingRegistry.Records) {
		if err := checkInstallRuns(options, target, registryPath); err != nil {
			return InstallReport{}, err
		}
	}

	receiptPath := registryPath + ".bootstrap.json"
	outerPath, outer, err := beginOuterTransaction("bootstrap", registryPath, target.targetPath)
	if err != nil {
		return InstallReport{}, err
	}
	transactionRoot := outer.TransactionRoot
	journaled := false
	defer func() {
		if !journaled {
			_ = os.RemoveAll(transactionRoot)
		}
	}()
	outer.VCSIdentity = SourceVCSIdentity(source.Root, source.Digest)
	outer.PackageDigest = source.Digest
	registryWasPresent := existingRegistryErr == nil
	retiredRecords := false
	if registryWasPresent {
		current := retireGlobalInvocationRecords(existingRegistry.Records, target, options, nil)
		retiredRecords = len(current) != len(existingRegistry.Records)
		existingRegistry.Records = current
	}
	if registryWasPresent {
		{
			for _, record := range existingRegistry.Records {
				if vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(target.targetPath) && record.PackageDigest == source.Digest && strings.TrimSpace(record.VCSIdentity) != "" {
					// The first install may have been sourced from a Git checkout,
					// while bootstrap necessarily reads the copied release tree.
					// Keep the authoritative identity already committed for this
					// target when the immutable package digest is unchanged.
					outer.VCSIdentity = record.VCSIdentity
					break
				}
			}
		}
	}
	{
		outer.InstalledTarget = vcs.CanonicalPath(target.targetPath)
	}
	if registryWasPresent {
		outer.Generation = existingRegistry.Epoch + 1
	}
	normalizeInstallCredentials(&outer.Generation, &outer.Lease, &outer.Token)
	outer.Registry, err = snapshotOuterFile(registryPath, filepath.Join(transactionRoot, "registry.before"))
	if err != nil {
		return InstallReport{}, err
	}
	outer.Receipt, err = snapshotOuterFile(receiptPath, filepath.Join(transactionRoot, "bootstrap-receipt.before"))
	if err != nil {
		return InstallReport{}, err
	}
	{
		record := installRegistryRecord(target, options)
		outer.Targets = append(outer.Targets, outerTargetSnapshot{TargetPath: target.targetPath, ResourcePath: record.ResourceRoot, ResourceExisted: exists(record.ResourceRoot)})
	}
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return InstallReport{}, err
	}
	journaled = true
	rollback := func(cause error) error {
		if restoreErr := restoreOuterJournal(outerPath, outer, false); restoreErr != nil {
			cause = fmt.Errorf("%w (rollback failed: %v)", cause, restoreErr)
		}
		return outerJournalFailure(outerPath, outer, cause)
	}
	if registryWasPresent && len(existingRegistry.Records) == 0 {
		writeBootstrapAdmissionRejection(registryPath, target, options, "", "an existing empty registry is not a fresh bootstrap boundary")
		return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: existing registry has no admission record for bootstrap"))
	}
	if registryWasPresent {
		for _, record := range existingRegistry.Records {
			if !validAdmissionRegistryRecord(record) {
				writeBootstrapAdmissionRejection(registryPath, target, options, record.ID, "an existing registry record cannot be reconciled")
				return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: existing registry record %q cannot be reconciled", record.ID))
			}
		}
	}
	expected, expectedErr := selectInstallPackageFiles(source, true)
	if expectedErr != nil {
		return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap source inventory failed: %w", expectedErr))
	}
	targetDigests := map[string]string{}
	targetRuntimeDigests := map[string]string{}
	{
		if targetErr := assertInstallSource(target.targetPath); targetErr != nil {
			writeBootstrapAdmissionRejection(registryPath, target, options, "", fmt.Sprintf("bootstrap target is not an installed artifact: %v", targetErr))
			return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target %s is not an installed artifact: %w", target.targetPath, targetErr))
		}
		observed := source
		var targetErr error
		if !vcs.SamePath(target.targetPath, source.Root) {
			observed, targetErr = validateInstallPackage(target.targetPath, source.Root)
			if targetErr != nil {
				return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target package validation failed: %w", targetErr))
			}
		}
		targetReceipt, targetErr := installedPackageIdentity(observed, target.host)
		if targetErr != nil {
			writeBootstrapAdmissionRejection(registryPath, target, options, "", fmt.Sprintf("bootstrap target receipt failed: %v", targetErr))
			return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target receipt failed: %w", targetErr))
		}
		targetExpected := expected
		hookFiles, err := installHookPayload(target, source, observed, existingRegistry.Records, options.SkipHooks)
		if err != nil {
			return InstallReport{}, rollback(err)
		}
		if len(hookFiles) > 0 {
			targetExpected = slices.Clone(expected)
			for path, body := range hookFiles {
				targetExpected = append(targetExpected, hookPackageEntry(path, body))
			}
			sort.Slice(targetExpected, func(i, j int) bool { return targetExpected[i].Path < targetExpected[j].Path })
		}
		if !sameInstallPackageFiles(targetExpected, targetReceipt.Entries) {
			editableDifference := false
			for _, record := range existingRegistry.Records {
				if vcs.SamePath(record.Target, target.targetPath) && record.RuntimeDigest != "" &&
					record.RuntimeDigest == runtimePackageDigest(targetReceipt.Entries) &&
					record.RuntimeDigest == runtimePackageDigest(targetExpected) {
					editableDifference = true
				}
			}
			if !editableDifference {
				return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target differs from source package"))
			}
		}
		targetDigests[vcs.CanonicalPath(target.targetPath)] = targetReceipt.Digest
		targetRuntimeDigests[vcs.CanonicalPath(target.targetPath)] = runtimePackageDigest(targetReceipt.Entries)
		if targetErr := runInstalledBinarySmoke(filepath.Join(target.targetPath, "bin", NativeBinaryName())); targetErr != nil {
			writeBootstrapAdmissionRejection(registryPath, target, options, "", fmt.Sprintf("bootstrap target smoke failed: %v", targetErr))
			return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target smoke failed: %w", targetErr))
		}
	}
	if registryWasPresent {
		for _, record := range existingRegistry.Records {
			targetKey := vcs.CanonicalPath(record.Target)
			if !strings.EqualFold(record.Status, "active") || targetDigests[targetKey] != "" {
				continue
			}
			if targetErr := assertInstallSource(record.Target); targetErr != nil {
				writeBootstrapAdmissionRejection(registryPath, target, options, record.ID, fmt.Sprintf("an existing active target is not an installed artifact: %v", targetErr))
				return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: existing registry target %q is not an installed artifact", record.Target))
			}
			observed, targetErr := validateInstallPackage(record.Target)
			if targetErr != nil {
				return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: existing registry target package validation failed: %w", targetErr))
			}
			targetReceipt, targetErr := registeredTargetIdentity(record, observed)
			if targetErr != nil {
				return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: existing registry target receipt failed: %w", targetErr))
			}
			targetDigests[targetKey] = targetReceipt.Digest
			targetRuntimeDigests[targetKey] = runtimePackageDigest(targetReceipt.Entries)
		}
	}
	if targetErr := runInstalledBinarySmoke(target.launcherPath); targetErr != nil {
		writeBootstrapAdmissionRejection(registryPath, target, options, "", fmt.Sprintf("bootstrap stable launcher smoke failed: %v", targetErr))
		return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap stable launcher smoke failed: %w", targetErr))
	}
	if faultErr := installFault("registry"); faultErr != nil {
		return InstallReport{}, rollback(faultErr)
	}
	// bootstrapRecord is the registry record a target should carry: an existing
	// record keeps its runtime identity and the source identity of its
	// published package.
	bootstrapRecord := func(target installTarget, existing *RegistryRecord) RegistryRecord {
		key := vcs.CanonicalPath(target.targetPath)
		record := installRegistryRecord(target, options)
		record.VCSIdentity, record.PackageDigest = outer.VCSIdentity, source.Digest
		record.InstalledDigest, record.RuntimeDigest = targetDigests[key], targetRuntimeDigests[key]
		if existing == nil {
			return record
		}
		record.ControlConfigCreated = existing.ControlConfigCreated
		record.ControlConfigs = existing.ControlConfigs
		record.HookLauncherPath = existing.HookLauncherPath
		record.RuntimeDigest = existing.RuntimeDigest
		if existing.RuntimeDigest != "" && existing.RuntimeDigest == targetRuntimeDigests[key] {
			record.InstalledDigest = existing.InstalledDigest
		}
		if bootstrapSourcePreservesIdentity(*existing, source.Root, record.InstalledDigest) {
			record.VCSIdentity, record.PackageDigest = existing.VCSIdentity, existing.PackageDigest
		}
		return record
	}
	existingByID := map[string]RegistryRecord{}
	if registryWasPresent {
		for _, record := range existingRegistry.Records {
			existingByID[record.ID] = record
			{
				desired := installRegistryRecord(target, options)
				sameTarget := vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(target.targetPath)
				if sameTarget && record.ID != desired.ID {
					writeBootstrapAdmissionRejection(registryPath, target, options, desired.ID, "bootstrap target already exists with a different registry record identity")
					return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target %s has an unaccounted registry identity", target.targetPath))
				}
				if record.ID == desired.ID && !sameTarget {
					writeBootstrapAdmissionRejection(registryPath, target, options, record.ID, "bootstrap target conflicts with an existing registry record")
					return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target conflicts with registry record %q", record.ID))
				}
				if sameTarget {
					expected := bootstrapRecord(target, &record)
					valid := validRegistryRecord(record)
					binding := sameRegistryBinding(record, expected)
					identity := sameRegistryIdentity(record, expected)
					if !strings.EqualFold(record.Status, "active") || !valid || !binding || !identity {
						reason := fmt.Sprintf("bootstrap target has a stale or incomplete registry identity (status=%s valid=%t binding=%t identity=%t)", record.Status, valid, binding, identity)
						writeBootstrapAdmissionRejection(registryPath, target, options, record.ID, reason)
						return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target %s cannot reconcile its existing registry identity: %s", target.targetPath, reason))
					}
				}
			}
		}
	}
	if registryWasPresent {
		desired := installRegistryRecord(target, options)
		if _, found := existingByID[desired.ID]; !found && !bootstrapHasSiblingAdmission(desired, existingRegistry.Records, source.Digest) {
			writeBootstrapAdmissionRejection(registryPath, target, options, desired.ID, "an existing registry has no admission record for the bootstrap target")
			return InstallReport{}, rollback(fmt.Errorf("UNREGISTERED_INSTALL: bootstrap target %s is missing from the existing registry", target.targetPath))
		}
	}

	records := make([]RegistryRecord, 0, 1)
	mutatesRegistry := retiredRecords
	createdResourceRoots := []string{}
	{
		var prior *RegistryRecord
		if existing, ok := existingByID[installRegistryRecord(target, options).ID]; ok {
			prior = &existing
		}
		desired := bootstrapRecord(target, prior)
		if !exists(desired.ResourceRoot) {
			if err := os.MkdirAll(desired.ResourceRoot, 0o700); err != nil {
				return InstallReport{}, rollback(fmt.Errorf("resource root setup failed: %w", err))
			}
			createdResourceRoots = append(createdResourceRoots, desired.ResourceRoot)
		}
		if prior != nil && strings.EqualFold(prior.Status, "active") && validRegistryRecord(*prior) && sameRegistryBinding(*prior, desired) && sameRegistryIdentity(*prior, desired) {
			records = append(records, *prior)
		} else {
			mutatesRegistry = true
			records = append(records, desired)
		}
	}
	registryDocument, loadErr := loadRegistryForCommit(registryPath)
	if loadErr != nil {
		for _, path := range createdResourceRoots {
			removeEmptyDirectory(path)
		}
		return InstallReport{}, rollback(loadErr)
	}
	registryDocument.Records = retireGlobalInvocationRecords(registryDocument.Records, target, options, nil)
	rollbackWithResources := func(cause error) error {
		for _, path := range createdResourceRoots {
			removeEmptyDirectory(path)
		}
		return rollback(cause)
	}
	if mutatesRegistry {
		if _, err := commitRegistryRecordsUnlocked(registryPath, registryDocument, records); err != nil {
			return InstallReport{}, rollbackWithResources(err)
		}
	}
	committedRegistry, err := LoadRegistry(registryPath)
	if err != nil {
		return InstallReport{}, rollbackWithResources(err)
	}
	outer.Phase = "registry-committed"
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return InstallReport{}, rollbackWithResources(err)
	}
	receipt := BootstrapReceipt{
		Operation: "bootstrap", Accepted: true, Registry: filepath.Clean(registryPath),
		Epoch: committedRegistry.Epoch, PackageDigest: source.Digest,
		VCSIdentity: outer.VCSIdentity, SourceRoot: filepath.ToSlash(vcs.CanonicalPath(source.Root)),
		SourceLstat: pathLstat(source.Root), Records: committedRegistry.Records,
		StateCreated: false, ObservedAt: nowReceiptTime(),
	}
	if err := writeJSONAtomically(receiptPath, receipt); err != nil {
		return InstallReport{}, rollback(err)
	}
	outer.Phase = "committed"
	if err := persistOuterJournal(outerPath, outer); err != nil {
		return InstallReport{}, rollback(err)
	}
	return InstallReport{Registry: filepath.ToSlash(registryPath), RegistryEpoch: committedRegistry.Epoch, ReceiptPath: filepath.ToSlash(receiptPath), BootstrapReceiptPath: filepath.ToSlash(receiptPath), VCSIdentity: outer.VCSIdentity, PackageDigest: source.Digest}, cleanupOuterJournal(outerPath, outer)
}

func bootstrapHasSiblingAdmission(desired RegistryRecord, records []RegistryRecord, packageDigest string) bool {
	for _, record := range records {
		if !strings.EqualFold(record.Status, "active") || !validAdmissionRegistryRecord(record) {
			continue
		}
		if record.PackageDigest == packageDigest &&
			record.Scope == desired.Scope &&
			vcs.CanonicalPath(record.ProjectRoot) == vcs.CanonicalPath(desired.ProjectRoot) &&
			vcs.CanonicalPath(record.LauncherPath) == vcs.CanonicalPath(desired.LauncherPath) {
			return true
		}
	}
	return false
}

func bootstrapSourcePreservesIdentity(record RegistryRecord, sourceRoot, installedDigest string) bool {
	publishedRoot := record.ReleaseRoot
	if publishedRoot == "" {
		publishedRoot = record.Target
	}
	return vcs.SamePath(sourceRoot, publishedRoot) &&
		record.InstalledDigest != "" && record.InstalledDigest == installedDigest &&
		record.PackageDigest != "" && record.VCSIdentity != ""
}

// A global installation can retire its derived registrations after the runs
// bound to those exact records finish.
func retireGlobalInvocationRecords(records []RegistryRecord, target installTarget, options InstallOptions, rebound []InstallReboundRun) []RegistryRecord {
	desired := installRegistryRecord(target, options)
	if desired.Scope != "global" {
		return records
	}
	return slices.DeleteFunc(slices.Clone(records), func(record RegistryRecord) bool {
		return record.Scope == "global" && record.Host == desired.Host &&
			strings.HasPrefix(record.ID, desired.ID+"-project-") && vcs.SamePath(record.Target, desired.Target) &&
			!slices.ContainsFunc(rebound, func(run InstallReboundRun) bool { return run.RecordID == record.ID })
	})
}

func bootstrapUnregisteredReceipt(registryPath string, target installTarget, options InstallOptions, reason string) AdmissionReceipt {
	record := installRegistryRecord(target, options)
	return AdmissionReceipt{
		Code: "UNREGISTERED_INSTALL", Status: "disabled", Accepted: false,
		RecordID: record.ID, Registry: registryPath, Target: record.Target,
		Scope: record.Scope, Host: record.Host, CanonicalPaths: record.CanonicalPaths,
		Reason: reason, CreatedAt: nowReceiptTime(),
	}
}

func writeBootstrapAdmissionRejection(registryPath string, target installTarget, options InstallOptions, recordID, reason string) {
	receipt := bootstrapUnregisteredReceipt(registryPath, target, options, reason)
	if strings.TrimSpace(recordID) != "" {
		receipt.RecordID = recordID
	}
	_ = writeAdmissionReceipt(registryPath, receipt)
}

func sameRegistryBinding(left, right RegistryRecord) bool {
	leftFields := []string{left.Target, left.LauncherPath, left.Scope, left.Host, left.HookConfig, left.HookLauncherPath, fmt.Sprint(left.SkipHooks), left.ProjectRoot, left.StateRoot, left.ResourceRoot, left.RuntimeSibling, left.ReleaseRoot}
	rightFields := []string{right.Target, right.LauncherPath, right.Scope, right.Host, right.HookConfig, right.HookLauncherPath, fmt.Sprint(right.SkipHooks), right.ProjectRoot, right.StateRoot, right.ResourceRoot, right.RuntimeSibling, right.ReleaseRoot}
	for index := range leftFields {
		if filepath.Clean(leftFields[index]) != filepath.Clean(rightFields[index]) {
			return false
		}
	}
	if len(left.CanonicalPaths) != len(right.CanonicalPaths) {
		return false
	}
	for key, value := range right.CanonicalPaths {
		if vcs.CanonicalPath(left.CanonicalPaths[key]) != vcs.CanonicalPath(value) {
			return false
		}
	}
	return true
}

func sameRegistryIdentity(left, right RegistryRecord) bool {
	return left.VCSIdentity == right.VCSIdentity &&
		left.PackageDigest == right.PackageDigest &&
		left.InstalledDigest == right.InstalledDigest &&
		left.RuntimeDigest == right.RuntimeDigest
}

func nowReceiptTime() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// SourceVCSIdentity identifies the source's own Git root or immutable package.
func SourceVCSIdentity(root, packageDigest string) string {
	rootAbs, absErr := filepath.Abs(root)
	if absErr != nil {
		rootAbs = filepath.Clean(root)
	}
	rootAbs = filepath.Clean(rootAbs)
	// Git searches parent directories for a repository. A release package inside
	// a test project must not inherit that project's HEAD as its own identity.
	if output, err := exec.Command("git", "-C", rootAbs, "rev-parse", "--show-toplevel").Output(); err == nil && vcs.CanonicalPath(strings.TrimSpace(string(output))) == vcs.CanonicalPath(rootAbs) {
		if output, err := exec.Command("git", "-C", rootAbs, "rev-parse", "HEAD").Output(); err == nil {
			if identity := strings.TrimSpace(string(output)); identity != "" {
				return "git:" + identity
			}
		}
	}
	if strings.TrimSpace(packageDigest) != "" {
		return "package:" + strings.TrimPrefix(strings.TrimSpace(packageDigest), "sha256:")
	}
	return "unknown"
}

func pathLstat(path string) PathLstat {
	path = filepath.Clean(path)
	identity := PathLstat{Path: filepath.ToSlash(path), RealPath: filepath.ToSlash(vcs.CanonicalPath(path)), Kind: "missing"}
	info, err := os.Lstat(path)
	if err != nil {
		return identity
	}
	identity.Mode = uint32(info.Mode().Perm())
	identity.Size = info.Size()
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		identity.Kind = "symlink"
	case info.IsDir():
		identity.Kind = "directory"
	case info.Mode().IsRegular():
		identity.Kind = "regular"
	default:
		identity.Kind = "nonregular"
	}
	return identity
}

func pathLstatIdentity(path string) (PathLstat, error) {
	identity := pathLstat(path)
	if identity.Kind == "missing" {
		return PathLstat{}, fmt.Errorf("path does not exist: %s", path)
	}
	if identity.Kind == "symlink" || identity.Kind == "nonregular" {
		return PathLstat{}, fmt.Errorf("path is not an immutable regular file or directory: %s", path)
	}
	identity.Digest = pathIdentityDigest(path, identity.Kind)
	if identity.Digest == "" {
		return PathLstat{}, fmt.Errorf("path digest is unavailable: %s", path)
	}
	return identity, nil
}

func pathIdentityDigest(path, kind string) string {
	var digest string
	if kind == "regular" {
		digest, _ = fileDigest(path)
	} else if kind == "directory" {
		if receipt, err := PackageReceipt(path); err == nil {
			digest = receipt.Digest
		}
	}
	return digest
}

func removeEmptyDirectory(path string) {
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 0 {
		return
	}
	_ = os.Remove(path)
}

func normalizeInstallHost(hostName string) (string, error) {
	descriptor, err := host.Lookup(hostName)
	if err != nil || !descriptor.Installable {
		return "", fmt.Errorf("unsupported --host %q (want %s)", hostName, strings.Join(host.InstallableNames(), ", "))
	}
	return descriptor.InstallName, nil
}

func normalizeInstallScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "global":
		return "global", nil
	case "project":
		return "project", nil
	default:
		return "", fmt.Errorf("unsupported --scope %q (want global or project)", scope)
	}
}

func assertInstallSource(source string) error {
	if !isFile(filepath.Join(source, "formal-gates.manifest.json")) {
		return fmt.Errorf("formal-gates source is incomplete; missing formal-gates.manifest.json under %s", source)
	}
	binaryRel := filepath.Join("bin", NativeBinaryName())
	if !isFile(filepath.Join(source, binaryRel)) {
		return fmt.Errorf("formal-gates native binary is missing at %s; build it first with: go build -o %s ./cmd/formal-gates", filepath.Join(source, binaryRel), filepath.Join("bin", NativeBinaryName()))
	}
	return nil
}

// The candidate binary owns its package contract; the installer owns admission
// and verifies the immutable bytes copied through its transaction.
func validateInstallPackage(root string, disjointFrom ...string) (PackageReceiptReport, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	if !info.IsDir() {
		return PackageReceiptReport{}, fmt.Errorf("package root is not a real directory: %s", root)
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	binary := filepath.Join(root, "bin", NativeBinaryName())
	if info, err := os.Lstat(filepath.Dir(binary)); err != nil || !info.IsDir() {
		return PackageReceiptReport{}, fmt.Errorf("package launcher directory is not a real directory: %s", filepath.Dir(binary))
	}
	if err := validateBinaryFormat(binary); err != nil {
		return PackageReceiptReport{}, err
	}
	command := exec.Command(binary, "package", "validate", "--root", root)
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		return PackageReceiptReport{}, fmt.Errorf("%s: %w: %s", binary, err, strings.TrimSpace(string(output)))
	}
	status, body, _ := strings.Cut(string(output), "\n")
	var receipt PackageReceiptReport
	if strings.TrimSpace(status) != "PASS formal-gates package validation" || json.Unmarshal([]byte(body), &receipt) != nil ||
		!filepath.IsAbs(receipt.Root) || !vcs.SamePath(receipt.Root, root) || len(receipt.Entries) == 0 || receipt.Digest != packageEntriesDigest(receipt.Entries) {
		return PackageReceiptReport{}, fmt.Errorf("%s: package validation returned an invalid receipt", binary)
	}
	for i, entry := range receipt.Entries {
		if !filepath.IsLocal(filepath.FromSlash(entry.Path)) || entry.Path == "." ||
			filepath.ToSlash(filepath.Clean(filepath.FromSlash(entry.Path))) != entry.Path ||
			entry.RealPath != filepath.Join(rootReal, filepath.FromSlash(entry.Path)) ||
			i > 0 && receipt.Entries[i-1].Path >= entry.Path {
			return PackageReceiptReport{}, fmt.Errorf("%s: package validation returned an invalid entry: %s", binary, entry.Path)
		}
	}
	receipt.Root = root
	if err := receipt.checkDisjoint(rootReal, disjointFrom); err != nil {
		return PackageReceiptReport{}, err
	}
	return receipt, nil
}

func newInstallTarget(hostName, scope, project string, registryPath ...string) (installTarget, error) {
	home := ""
	if scope == "global" {
		var err error
		home, err = installHomeDir()
		if err != nil {
			return installTarget{}, err
		}
	}
	descriptor, err := host.Lookup(hostName)
	if err != nil {
		return installTarget{}, err
	}
	registry := ""
	if len(registryPath) != 0 {
		registry = registryPath[0]
	}
	base, hookConfig, managedRulePath, err := installTargetPaths(descriptor, home, project, scope, registry)
	if err != nil {
		return installTarget{}, err
	}
	if managedRulePath != "" {
		managedRulePath = filepath.Clean(managedRulePath)
	}
	if hookConfig != "" {
		hookConfig = filepath.Clean(hookConfig)
	}
	return installTarget{host: hostName, scope: scope, targetPath: filepath.Clean(filepath.Join(base, "formal-gates")), hookConfig: hookConfig, managedRulePath: managedRulePath}, nil
}

type installPathResolver func(home, project, scope, registry string) (base, hookConfig, managedRulePath string, err error)

func installTargetPaths(descriptor host.Descriptor, home, project, scope, registry string) (string, string, string, error) {
	if paths := platformAdapters[descriptor.ID].paths; paths != nil {
		return paths(home, project, scope, registry)
	}
	if scope == "global" {
		return filepath.Join(home, filepath.FromSlash(descriptor.Paths.GlobalBase)),
			joinOptionalPath(home, descriptor.Paths.GlobalHookConfig),
			joinOptionalPath(home, descriptor.Paths.GlobalManaged), nil
	}
	return filepath.Join(project, filepath.FromSlash(descriptor.Paths.ProjectBase)),
		joinOptionalPath(project, descriptor.Paths.ProjectHookConfig),
		joinOptionalPath(project, descriptor.Paths.ProjectManaged), nil
}

func joinOptionalPath(root, relative string) string {
	if strings.TrimSpace(relative) == "" {
		return ""
	}
	return filepath.Join(root, filepath.FromSlash(relative))
}

func resolveInstallTarget(host, scope, project string, registryPath ...string) (installTarget, error) {
	normalizedHost, err := normalizeInstallHost(host)
	if err != nil {
		return installTarget{}, err
	}
	normalizedScope, err := normalizeInstallScope(scope)
	if err != nil {
		return installTarget{}, err
	}
	projectAbs := ""
	if normalizedScope == "project" || strings.TrimSpace(project) != "" {
		if strings.TrimSpace(project) == "" {
			return installTarget{}, fmt.Errorf("--project is required when --scope project is used")
		}
		projectAbs, err = filepath.Abs(project)
		if err != nil {
			return installTarget{}, err
		}
		projectAbs = filepath.Clean(projectAbs)
	}
	return newInstallTarget(normalizedHost, normalizedScope, projectAbs, registryPath...)
}

func installTargetReport(target installTarget) InstallTargetReport {
	return InstallTargetReport{
		Host:            target.host,
		TargetPath:      filepath.ToSlash(target.targetPath),
		LauncherPath:    filepath.ToSlash(target.launcherPath),
		HookConfig:      filepath.ToSlash(target.hookConfig),
		ManagedRulePath: filepath.ToSlash(target.managedRulePath),
	}
}

func installHomeDir() (string, error) {
	for _, name := range []string{"HOME", "USERPROFILE"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			abs, err := filepath.Abs(value)
			if err != nil {
				return "", err
			}
			return filepath.Clean(abs), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot resolve home directory: %w", err)
	}
	return filepath.Clean(home), nil
}

func isScriptRuntimeExtension(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ps1", ".psm1", ".psd1", ".py", ".pyc", ".pyo", ".sh", ".bash", ".bat", ".cmd", ".js", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

func copyFile(from, to string, mode os.FileMode) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(to, data, mode.Perm()); err != nil {
		return err
	}
	return os.Chmod(to, mode.Perm())
}

type hookCapability struct {
	configure  func(target installTarget, workingPath string, before []byte) (bool, error)
	remove     func(installTarget) error
	document   func(installTarget, map[string]any) error
	registered func(installTarget) bool
	// generatedFiles maps installed paths to their native JSON configuration.
	generatedFiles map[string]func(installTarget) any
	// drivers are the host-loaded files copied from the candidate package.
	drivers []hostDriver
}

func configureHookConfig(target installTarget, workingPath string) (bool, error) {
	if strings.TrimSpace(target.hookConfig) == "" {
		return false, nil
	}
	adapter, err := platformAdapterFor(target.host)
	if err != nil || adapter.hook.configure == nil {
		return false, fmt.Errorf("host %q has no hook install capability", target.host)
	}
	before, err := os.ReadFile(workingPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	return adapter.hook.configure(target, workingPath, before)
}

func configureGenericInstallHook(target installTarget, workingPath string, before []byte) (bool, error) {
	config, err := parseHookConfig(target.hookConfig, before)
	if err != nil {
		return false, err
	}
	if err := configureGenericHookDocument(target, config); err != nil {
		return false, err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return false, err
	}
	desiredBytes := append(data, '\n')
	if string(before) == string(desiredBytes) {
		return false, nil
	}
	if err := writeJSONAtomically(workingPath, config); err != nil {
		return false, err
	}
	return true, nil
}

func configureGenericHookDocument(target installTarget, config map[string]any) error {
	descriptor, err := host.Lookup(target.host)
	if err != nil {
		return err
	}
	hooks := hookObject(config)
	gateArgs := []string{"hook", "decide"}
	// Bind the provider when hooks need its protocol, transcript parser or
	// native project context.
	if descriptor.Hook.BindProvider {
		gateArgs = append(gateArgs, "--provider", descriptor.ID)
	}
	gateCommand := nativeInstallCommand(targetLauncherPath(target), gateArgs...)
	desired := map[string][]any{}
	shape := string(descriptor.Hook.Kind)
	switch descriptor.Hook.Kind {
	case host.HookNested:
		for _, event := range descriptor.Hook.Events() {
			desired[event] = append(desired[event], nestedHookEntry(descriptor.Hook.GateMatcher, gateCommand, descriptor.Hook.GateTimeout))
		}
	case host.HookFlat:
		config["version"] = float64(1)
		for _, event := range descriptor.Hook.Events() {
			desired[event] = append(desired[event], flatHookEntry(gateCommand))
		}
	}
	if descriptor.ID == host.Codex {
		for _, event := range codexWorkerHookEvents {
			desired[event] = append(desired[event], codexWorkerHook(event))
		}
	}
	for event, entries := range desired {
		existing, _ := hooks[event].([]any)
		hooks[event] = append(removeFormalGatesHookEntries(existing, target, shape), entries...)
	}
	for event, value := range hooks {
		if _, ok := desired[event]; ok {
			continue
		}
		existing, ok := value.([]any)
		if !ok {
			continue
		}
		remaining := removeFormalGatesHookEntries(existing, target, shape)
		if len(existing) != 0 && len(remaining) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = remaining
		}
	}
	config["hooks"] = hooks
	return nil
}

func removeInstallHooks(target installTarget) error {
	if strings.TrimSpace(target.hookConfig) == "" {
		return nil
	}
	descriptor, err := host.Lookup(target.host)
	if err != nil {
		return err
	}
	adapter, ok := platformAdapters[descriptor.ID]
	if !ok || adapter.hook.remove == nil {
		return fmt.Errorf("host %q has no hook removal capability", descriptor.ID)
	}
	return adapter.hook.remove(target)
}

func removeGenericInstallHooks(target installTarget) error {
	if !isFile(target.hookConfig) {
		return nil
	}
	descriptor, err := host.Lookup(target.host)
	if err != nil {
		return err
	}
	config, err := readHookConfig(target.hookConfig)
	if err != nil {
		return err
	}
	hooks, ok := config["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	before, _ := json.Marshal(config)
	shape := string(descriptor.Hook.Kind)
	for event, value := range hooks {
		existing, ok := value.([]any)
		if !ok {
			continue
		}
		remaining := removeFormalGatesHookEntries(existing, target, shape)
		if len(existing) != 0 && len(remaining) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = remaining
		}
	}
	if len(config) == 1 || descriptor.Hook.Kind == host.HookFlat && len(config) == 2 && config["version"] == float64(1) {
		empty := true
		for _, value := range hooks {
			entries, ok := value.([]any)
			if !ok || len(entries) != 0 {
				empty = false
				break
			}
		}
		if empty {
			return os.Remove(target.hookConfig)
		}
	}
	after, _ := json.Marshal(config)
	if string(before) == string(after) {
		return nil
	}
	return writeJSONAtomically(target.hookConfig, config)
}

func readHookConfig(path string) (map[string]any, error) {
	if !isFile(path) {
		return map[string]any{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseHookConfig(path, data)
}

func parseHookConfig(path string, data []byte) (map[string]any, error) {
	if strings.TrimSpace(string(data)) == "" {
		return map[string]any{}, nil
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("existing hook config is not valid JSON; refusing to touch it: %s", path)
	}
	if config == nil {
		return nil, fmt.Errorf("existing hook config must be a JSON object; refusing to touch it: %s", path)
	}
	if rawHooks, present := config["hooks"]; present {
		hooks, ok := rawHooks.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("existing hook config has malformed hooks object; refusing to touch it: %s", path)
		}
		for event, rawEntries := range hooks {
			if _, ok := rawEntries.([]any); !ok {
				return nil, fmt.Errorf("existing hook config has malformed %s entries; refusing to touch it: %s", event, path)
			}
		}
	}
	return config, nil
}

func hookObject(config map[string]any) map[string]any {
	hooks, ok := config["hooks"].(map[string]any)
	if !ok {
		hooks = map[string]any{}
	}
	return hooks
}

func hasGenericHookRegistration(target installTarget) bool {
	descriptor, err := host.Lookup(target.host)
	if err != nil {
		return false
	}
	config, err := readHookConfig(target.hookConfig)
	if err != nil {
		return false
	}
	events := []string{descriptor.Hook.GateEvent}
	if descriptor.ID == host.Codex {
		events = codexWorkerHookEvents
	}
	hooks := hookObject(config)
	shape := string(descriptor.Hook.Kind)
	for _, event := range events {
		entries, _ := hooks[event].([]any)
		for _, entry := range entries {
			entryMap, _ := entry.(map[string]any)
			if nested, ok := nestedHookEntries(entryMap, shape); ok {
				for _, child := range nested {
					if isInstallerHookValue(entryMap, child, target, shape) {
						return true
					}
				}
			} else if isInstallerHookValue(nil, entry, target, shape) {
				return true
			}
		}
	}
	return false
}

func nestedHookEntry(matcher, command string, timeout bool) map[string]any {
	hook := map[string]any{
		"type":    "command",
		"command": command,
	}
	if timeout {
		hook["timeout"] = float64(30)
	}
	return map[string]any{
		"matcher": matcher,
		"hooks":   []any{hook},
	}
}

func flatHookEntry(command string) map[string]any {
	return map[string]any{
		"command":    command,
		"timeout":    float64(30),
		"failClosed": true,
	}
}

var codexWorkerHookEvents = []string{"SubagentStart", "Stop"}

func codexWorkerHook(event string) map[string]any {
	input := map[string]any{"operation": "hook", "hook_event_name": "${hook_event_name}", "session_id": "${session_id}", "turn_id": "${turn_id}", "transcript_path": "${transcript_path}"}
	if event == "SubagentStart" {
		input["agent_id"] = "${agent_id}"
	}
	return map[string]any{"hooks": []any{map[string]any{"type": "mcp_tool", "server": controlServerName, "tool": host.WorkerTool, "input": input, "timeout": float64(300)}}}
}

func nestedHookEntries(entry map[string]any, shape string) ([]any, bool) {
	if shape != "nested" {
		return nil, false
	}
	children, ok := entry["hooks"].([]any)
	return children, ok
}

func removeFormalGatesHookEntries(entries []any, target installTarget, shape string) []any {
	kept := make([]any, 0, len(entries))
	for _, entry := range entries {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		if nested, ok := nestedHookEntries(entryMap, shape); ok {
			remaining := make([]any, 0, len(nested))
			for _, hook := range nested {
				if !isInstallerHookValue(entryMap, hook, target, shape) {
					remaining = append(remaining, hook)
				}
			}
			if len(remaining) == len(nested) {
				kept = append(kept, entryMap)
			} else if len(remaining) > 0 {
				entryMap["hooks"] = remaining
				kept = append(kept, entryMap)
			}
			continue
		}
		if !isInstallerHookValue(nil, entryMap, target, shape) {
			kept = append(kept, entryMap)
		}
	}
	return kept
}

func isInstallerHookValue(parent map[string]any, value any, target installTarget, shape string) bool {
	command, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if target.host == host.Codex && shape == "nested" {
		for _, event := range codexWorkerHookEvents {
			expected := codexWorkerHook(event)
			if exactObjectKeys(parent, "hooks") && reflect.DeepEqual(command, expected["hooks"].([]any)[0]) {
				return true
			}
		}
	}
	commandText, ok := command["command"].(string)
	if !ok || !installerHookCommands(target)[normalizeHookCommand(commandText)] {
		return false
	}
	if shape == "nested" {
		descriptor, err := host.Lookup(target.host)
		if err != nil || !exactObjectKeys(parent, "matcher", "hooks") {
			return false
		}
		matcher, ok := parent["matcher"].(string)
		if !ok || (matcher != descriptor.Hook.GateMatcher && matcher != "*" && matcher != ".*") {
			return false
		}
		return exactNestedHookShape(command, target.host) ||
			(exactLegacyNestedHookShape(command) &&
				(isLegacyInstallerHookCommand(commandText) || isLegacyCodexGateCommand(commandText, target)))
	}
	return exactFlatHookShape(command) ||
		(exactLegacyFlatHookShape(command) && isLegacyInstallerHookCommand(commandText))
}

func installerHookCommands(target installTarget) map[string]bool {
	commands := map[string]bool{}
	launchers := []string{targetLauncherPath(target), filepath.Join(target.targetPath, "bin", NativeBinaryName())}
	if target.hookLauncherPath != "" {
		launchers = append(launchers, target.hookLauncherPath)
	}
	add := func(args ...string) {
		for _, launcher := range launchers {
			commands[normalizeHookCommand(nativeInstallCommand(launcher, args...))] = true
		}
	}
	gateArgs := []string{"hook", "decide"}
	if descriptor, err := host.Lookup(target.host); err == nil && descriptor.Hook.BindProvider {
		add("hook", "decide")
		gateArgs = append(gateArgs, "--provider", descriptor.ID)
	}
	add(gateArgs...)
	// Remove installer-owned lifecycle hooks from supported disk configurations.
	if descriptor, err := host.Lookup(target.host); err == nil {
		for _, event := range retiredLifecycleHookEvents(descriptor.ID) {
			add("lifecycle", "capture", "--provider", descriptor.ID, "--event", event)
		}
	}
	for _, command := range retiredInstallerHookCommands {
		commands[command] = true
	}
	return commands
}

func retiredLifecycleHookEvents(provider string) []string {
	return platformAdapters[provider].retiredHookEvents
}

func exactNestedHookShape(value map[string]any, hostName string) bool {
	if value == nil || value["type"] != "command" {
		return false
	}
	if descriptor, err := host.Lookup(hostName); err == nil && descriptor.Hook.GateTimeout {
		return exactObjectKeys(value, "type", "command", "timeout") && value["timeout"] == float64(30)
	}
	return exactObjectKeys(value, "type", "command")
}

func exactFlatHookShape(value map[string]any) bool {
	return value != nil && exactObjectKeys(value, "command", "timeout", "failClosed") &&
		value["timeout"] == float64(30) && value["failClosed"] == true
}

func exactLegacyNestedHookShape(value map[string]any) bool {
	return value != nil && exactObjectKeys(value, "type", "command") && value["type"] == "command"
}

func exactLegacyFlatHookShape(value map[string]any) bool {
	return value != nil && exactObjectKeys(value, "command")
}

var retiredInstallerHookCommands = []string{"pwsh -File hooks/enforce-gate-sequence.ps1", "pwsh -File hooks/capture-subagent-receipt.ps1"}

func isLegacyInstallerHookCommand(command string) bool {
	return slices.Contains(retiredInstallerHookCommands, command)
}

func isLegacyCodexGateCommand(command string, target installTarget) bool {
	if descriptor, err := host.Lookup(target.host); err != nil || !platformAdapters[descriptor.ID].retiredBareGate {
		return false
	}
	want := normalizeHookCommand(command)
	// Installer-owned commands support both the fixed launcher and target/bin
	// shapes so install can replace them and uninstall can remove them.
	return want == normalizeHookCommand(nativeInstallCommand(targetLauncherPath(target), "hook", "decide")) ||
		target.hookLauncherPath != "" && want == normalizeHookCommand(nativeInstallCommand(target.hookLauncherPath, "hook", "decide")) ||
		want == normalizeHookCommand(nativeInstallCommand(filepath.Join(target.targetPath, "bin", NativeBinaryName()), "hook", "decide"))
}

func exactObjectKeys(value map[string]any, expected ...string) bool {
	if value == nil || len(value) != len(expected) {
		return false
	}
	keys := make(map[string]bool, len(expected))
	for _, key := range expected {
		keys[key] = true
	}
	for key := range value {
		if !keys[key] {
			return false
		}
	}
	return true
}

func nativeInstallCommand(skillRoot string, args ...string) string {
	launcher := skillRoot
	if filepath.Base(filepath.Clean(launcher)) != NativeBinaryName() {
		launcher = filepath.Join(skillRoot, "bin", NativeBinaryName())
	}
	parts := []string{commandline.QuoteArg(launcher)}
	for _, arg := range args {
		if isPlainCommandToken(arg) {
			parts = append(parts, arg)
			continue
		}
		parts = append(parts, commandline.QuoteArg(arg))
	}
	return strings.Join(parts, " ")
}

func targetLauncherPath(target installTarget) string {
	if strings.TrimSpace(target.launcherPath) != "" {
		return target.launcherPath
	}
	return filepath.Join(target.targetPath, "bin", NativeBinaryName())
}

// normalizeHookCommand 支持 exe 路径带双引号或不带双引号的 install 命令形状。
func normalizeHookCommand(command string) string {
	command = strings.ReplaceAll(command, `"`, "")
	// Hook configs may preserve Windows backslashes while the installer
	// compares against a slash-normalized launcher path.  Normalize both
	// separators so uninstall/upgrade recognizes its own hook cross-platform.
	return strings.ReplaceAll(command, `\`, "/")
}

func isPlainCommandToken(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			continue
		}
		if r >= '0' && r <= '9' {
			continue
		}
		switch r {
		case '-', '_', '.', '/':
			continue
		default:
			return false
		}
	}
	return true
}

// retainedReceiptTargets keeps the receipt entries of other targets that are
// still registered: each target's published prompt baseline must survive
// installing another host or scope into the same registry.
func retainedReceiptTargets(current, previous []InstallTargetReport, records []RegistryRecord) []InstallTargetReport {
	registered := func(target string) bool {
		return slices.ContainsFunc(records, func(record RegistryRecord) bool {
			return vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(target)
		})
	}
	installed := func(target string) bool {
		return slices.ContainsFunc(current, func(entry InstallTargetReport) bool {
			return vcs.CanonicalPath(entry.TargetPath) == vcs.CanonicalPath(target)
		})
	}
	var retained []InstallTargetReport
	for _, target := range previous {
		if !installed(target.TargetPath) && registered(target.TargetPath) {
			retained = append(retained, target)
		}
	}
	return retained
}
