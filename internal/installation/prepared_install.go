package installation

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/installation/registry"
)

// preparedInstall holds the previously validated inputs that cannot be
// reconstructed from a switched tree or an interrupted caller.
type preparedInstall struct {
	Options          InstallOptions
	Trees            []stagedInstallTree
	Manifest         []PackageEntry
	SourceLstat      PathLstat
	Report           InstallReport
	Registry         RegistryDocument
	RecordID         string
	HostFiles        int
	HostConfig       *preparedHostConfig `json:",omitempty"`
	HookChanged      bool
	RuleChanged      bool
	ControlChanged   bool
	HookLauncherPath string `json:",omitempty"`
}

func (j *outerInstallJournal) prepareHostFiles(target installTarget, stage string, rule string, files map[string][]byte) error {
	p := j.PreparedInstall
	snapshot := j.Targets[0]
	private := filepath.Join(j.TransactionRoot, "host")
	if err := os.MkdirAll(private, 0700); err != nil {
		return err
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		relative := filepath.FromSlash(path)
		before, err := snapshotOuterFile(filepath.Join(stage, relative), filepath.Join(private, fmt.Sprintf("tree-%d.before", len(j.Publication))))
		if err != nil {
			return err
		}
		before.Path = filepath.Join(target.targetPath, relative)
		if err := j.prepareHostFile(before, files[path], hostDriverFileMode); err != nil {
			return err
		}
	}
	p.HostFiles = len(j.Publication)
	if p.Options.SkipHooks {
		return nil
	}
	return p.prepareHostConfig(target, snapshot, private, rule)
}

func (j *outerInstallJournal) prepareHostFile(before outerFileSnapshot, data []byte, mode os.FileMode) error {
	if changed, err := differsFromFileSnapshot(before, data); err != nil || !changed {
		return err
	}
	return j.preparePublicationMode(before, data, mode)
}

func (j *outerInstallJournal) prepareRunBindings(target installTarget, runs []app.InstallationRun) error {
	if j.RegistryPath == "" {
		return nil
	}
	// The registry precedes run bindings. Its final installed-tree digest will
	// be filled from the actual destination after installed-path validation.
	j.Publication = append(j.Publication, j.Registry)
	plan := j.PreparedInstall
	var replacements []app.Admission
	for _, record := range plan.Registry.Records {
		if record.Generation != j.Generation {
			continue
		}
		replacements = append(replacements, app.Admission{RegistryPath: j.RegistryPath, Target: record.Target, InstalledTargetIdentity: record.ID, PackageDigest: record.PackageDigest, Generation: record.Generation, Lease: record.Lease, Token: record.Token})
	}
	for _, run := range runs {
		files, admission, err := app.InstallationRebinding(run, replacements)
		if err != nil {
			return err
		}
		for _, path := range slices.Sorted(maps.Keys(files)) {
			before, err := snapshotOuterFile(path, filepath.Join(j.TransactionRoot, fmt.Sprintf("run-%d.before", len(j.Publication))))
			if err != nil {
				return err
			}
			if err := j.preparePublication(before, files[path]); err != nil {
				return err
			}
		}
		plan.Report.ReboundRuns = append(plan.Report.ReboundRuns, InstallReboundRun{InstallationRun: run, RecordID: admission.InstalledTargetIdentity, Generation: admission.Generation})
	}
	plan.Registry.Records = retireGlobalInvocationRecords(plan.Registry.Records, target, plan.Options, plan.Report.ReboundRuns)
	return nil
}

func switchInstallTrees(path string, journal *outerInstallJournal) error {
	for i := range journal.PreparedInstall.Trees {
		tree := &journal.PreparedInstall.Trees[i]
		if _, err := os.Lstat(tree.Temp); errors.Is(err, os.ErrNotExist) {
			// Rename consumed the staging name. The next phase verifies the
			// expected identity at its original destination.
			continue
		} else if err != nil {
			return err
		}
		if tree.binary == nil {
			if err := reserveInstallTrees(journal.PreparedInstall.Trees[i : i+1]); err != nil {
				return err
			}
		}
		if err := switchPreparedInstallTree(tree, journal.PreparedInstall.Options.Force); err != nil {
			return err
		}
	}
	journal.Phase = registry.Switched
	return persistOuterJournal(path, *journal)
}

func (j *outerInstallJournal) prepareInstallRegistry(target installTarget, replaceLauncher bool, runs []app.InstallationRun) error {
	prepared := j.PreparedInstall
	record := installRegistryRecord(target, prepared.Options)
	record.VCSIdentity, record.PackageDigest = j.VCSIdentity, j.PackageDigest
	prepared.RecordID = record.ID
	if !prepared.Options.SkipHooks && len(j.Targets[0].Controls) > 0 {
		record.ControlConfigs = map[string]bool{}
		for _, control := range j.Targets[0].Controls {
			record.ControlConfigs[control.Path] = !control.Existed
		}
	}
	if j.RegistryPath == "" {
		prepared.Registry.Records = []RegistryRecord{record}
		return nil
	}
	document, err := loadRegistryForCommit(j.RegistryPath)
	if err != nil {
		return fmt.Errorf("installation registry admission bridge load failed: %w", err)
	}
	var previousTarget RegistryRecord
	for _, previous := range document.Records {
		if record.ID != previous.ID || !vcs.SamePath(record.Target, previous.Target) {
			continue
		}
		previousTarget = previous
		if prepared.Options.SkipHooks {
			record.HookLauncherPath = previous.HookLauncherPath
		}
		record.ControlConfigCreated = previous.ControlConfigCreated
		if len(previous.ControlConfigs) != 0 && record.ControlConfigs == nil {
			record.ControlConfigs = map[string]bool{}
		}
		for path, created := range previous.ControlConfigs {
			record.ControlConfigs[path] = record.ControlConfigs[path] || created
		}
		if path := controlConfigPath(target); record.ControlConfigCreated && path != "" && record.ControlConfigs != nil {
			record.ControlConfigs[filepath.Clean(path)] = true
			record.ControlConfigCreated = false
		}
		break
	}
	j.Generation, j.Lease = document.Epoch+1, ""
	normalizeInstallCredentials(&j.Generation, &j.Lease, &j.Token)
	record.Generation, record.Lease, record.Token = j.Generation, j.Lease, j.Token
	replacements := []RegistryRecord{record}
	for _, previous := range document.Records {
		if previous.ID == record.ID || !strings.EqualFold(previous.Status, "active") || !affectsInstallRecord(previous, target, replaceLauncher) {
			continue
		}
		previous.Generation, previous.Lease, previous.Token = j.Generation, "", ""
		if vcs.SamePath(previous.Target, record.Target) {
			previous.PackageDigest, previous.VCSIdentity = record.PackageDigest, record.VCSIdentity
		}
		replacements = append(replacements, previous)
	}
	prepared.Registry, err = prepareRegistryCommit(document, replacements)
	if err != nil {
		return err
	}
	if err := j.prepareRunBindings(target, runs); err != nil {
		return err
	}
	j.ReleaseToRetire, err = j.supersededRelease(previousTarget)
	return err
}

func (j *outerInstallJournal) supersededRelease(previous RegistryRecord) (string, error) {
	if previous.ReleaseRoot == "" || !strings.EqualFold(previous.Status, "active") || !validAdmissionRegistryRecord(previous) {
		return "", nil
	}
	release := vcs.CanonicalPath(previous.ReleaseRoot)
	plan := j.PreparedInstall
	if pathOverlaps(release, vcs.CanonicalPath(plan.Options.Source)) || pathOverlaps(release, vcs.CanonicalPath(j.RegistryPath)) {
		return "", nil
	}
	for _, current := range plan.Registry.Records {
		for name, path := range current.CanonicalPaths {
			if name != "projectRoot" && pathOverlaps(release, vcs.CanonicalPath(path)) {
				return "", nil
			}
		}
		for path := range current.ControlConfigs {
			if pathOverlaps(release, vcs.CanonicalPath(path)) {
				return "", nil
			}
		}
	}
	retired := retiredInstallTreePath(release, j.Token)
	if _, err := os.Lstat(retired); err == nil {
		return "", fmt.Errorf("install retirement path already exists: %s", retired)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return release, nil
}

func completePreparedInstall(path string, journal *outerInstallJournal) (InstallReport, error) {
	report, err := finishPreparedInstall(path, journal)
	var conflict installPublicationConflict
	if err == nil || journal.Phase == registry.Publishing || errors.As(err, &conflict) {
		return report, err
	}
	if restoreErr := restoreOuterJournal(path, *journal, false); restoreErr != nil {
		err = fmt.Errorf("%w (rollback failed: %v)", err, restoreErr)
	}
	return InstallReport{}, outerJournalFailure(path, *journal, err)
}

func finishPreparedInstall(path string, j *outerInstallJournal) (InstallReport, error) {
	plan := j.PreparedInstall
	defer releaseInstallTrees(plan.Trees)
	if j.Phase == registry.Switching {
		if err := switchInstallTrees(path, j); err != nil {
			return InstallReport{}, err
		}
	}
	if j.Phase == registry.Switched {
		if err := installFault("switched"); err != nil {
			return InstallReport{}, err
		}
		for _, tree := range plan.Trees {
			if err := verifySwitchedInstallTree(tree); err != nil {
				return InstallReport{}, err
			}
		}
		if err := installFault("post-switch-smoke"); err != nil {
			return InstallReport{}, err
		}
		j.Phase = registry.SmokePassed
		if err := persistOuterJournal(path, *j); err != nil {
			return InstallReport{}, err
		}
	}
	if err := j.publishPreparedHostFiles(path); err != nil {
		return InstallReport{}, err
	}
	if err := installFault("pointer"); err != nil {
		return InstallReport{}, err
	}
	source := filepath.Join(plan.Trees[0].Destination, "bin", NativeBinaryName())
	if err := publishPreparedLauncher(path, j, source); err != nil {
		return InstallReport{}, err
	}
	if err := runInstalledBinarySmoke(j.Binary.Path); err != nil {
		return InstallReport{}, fmt.Errorf("stable launcher smoke failed: %w", err)
	}
	report, err := prepareInstallReceipts(j)
	if err != nil {
		return InstallReport{}, err
	}
	j.Phase = registry.Publishing
	if err := persistOuterJournal(path, *j); err != nil {
		return InstallReport{}, err
	}
	return report, finishInstallPublication(path, *j)
}

func publishPreparedLauncher(path string, journal *outerInstallJournal, source string) error {
	before := journal.Binary
	if vcs.SamePath(source, before.Path) {
		return nil
	}
	want, err := packageLauncherDigest(journal.PreparedInstall.Manifest)
	if err != nil {
		return err
	}
	stage := filepath.Join(filepath.Dir(before.Path), ".formal-gates-launcher-"+journal.Token)
	if info, err := os.Lstat(before.Path); err == nil {
		if info.Mode().IsRegular() {
			current, err := fileDigest(before.Path)
			if err != nil || current == want {
				return err
			}
			original, err := fileDigest(before.Backup)
			if !before.Existed || before.Kind != "regular" || err != nil || current != original {
				return installPublicationConflict{before.Path}
			}
		} else if link, err := os.Readlink(before.Path); !before.Existed || before.Kind != "symlink" || err != nil || link != before.LinkTarget {
			return installPublicationConflict{before.Path}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if before.Existed {
		return installPublicationConflict{before.Path}
	}
	return publishOuterBinary(path, journal, source, stage, want)
}

func packageLauncherDigest(entries []PackageEntry) (string, error) {
	name := "bin/" + NativeBinaryName()
	for _, entry := range entries {
		if entry.Path == name {
			return entry.SHA256, nil
		}
	}
	return "", fmt.Errorf("candidate package is missing launcher %s", name)
}

func installedLauncherDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("stable launcher is not a regular file: %s", path)
	}
	return fileDigest(path)
}

func prepareInstallReceipts(j *outerInstallJournal) (InstallReport, error) {
	plan := j.PreparedInstall
	sourceAbs := plan.Options.Source
	options, registryPath, vcsIdentity := plan.Options, j.RegistryPath, j.VCSIdentity
	index := slices.IndexFunc(plan.Registry.Records, func(record RegistryRecord) bool {
		return record.ID == plan.RecordID
	})
	if index < 0 {
		return InstallReport{}, fmt.Errorf("prepared installation registry target is missing")
	}
	record := plan.Registry.Records[index]
	snapshot := j.Targets[0]
	target := installTarget{host: record.Host, targetPath: record.Target, launcherPath: j.Binary.Path, hookConfig: snapshot.HookPath, managedRulePath: snapshot.RulePath}
	for _, control := range snapshot.Controls {
		target.controlPaths = append(target.controlPaths, control.Path)
	}
	report := plan.Report
	_, installedReceipt, err := installedPackageReceipt(target.targetPath, target.host, sourceAbs)
	if err != nil {
		return InstallReport{}, err
	}
	if err := os.MkdirAll(record.ResourceRoot, 0700); err != nil {
		return InstallReport{}, fmt.Errorf("resource root setup failed: %w", err)
	}
	hookChanged, controlChanged, managedRuleChanged := plan.HookChanged, plan.ControlChanged, plan.RuleChanged
	releaseRoot := record.ReleaseRoot
	canonicalNamespaces := map[string]string{"sourceRoot": vcs.CanonicalPath(sourceAbs), "target": vcs.CanonicalPath(target.targetPath), "launcher": vcs.CanonicalPath(target.launcherPath), "projectRoot": vcs.CanonicalPath(record.ProjectRoot), "stateRoot": vcs.CanonicalPath(record.StateRoot), "resourceRoot": vcs.CanonicalPath(record.ResourceRoot), "runtimeSibling": vcs.CanonicalPath(record.RuntimeSibling)}
	if registryPath != "" {
		canonicalNamespaces["registry"] = vcs.CanonicalPath(registryPath)
	}
	if releaseRoot != "" {
		canonicalNamespaces["releaseRoot"] = vcs.CanonicalPath(releaseRoot)
	}
	targetReport := InstallTargetReport{
		Host:            target.host,
		TargetPath:      filepath.ToSlash(target.targetPath),
		LauncherPath:    filepath.ToSlash(target.launcherPath),
		ManagedRulePath: filepath.ToSlash(target.managedRulePath),
		SourceRoot:      filepath.ToSlash(sourceAbs),
		SourceDigest:    j.PackageDigest,
		InstalledDigest: installedReceipt.Digest,
		Manifest:        plan.Manifest,
		Disjoint:        installedReceipt.Disjoint,
		CanonicalPaths:  canonicalNamespaces,
		Smoke:           "PASS",
		VCSIdentity:     vcsIdentity,
		PackageDigest:   j.PackageDigest,
		ReleaseRoot:     releaseRoot,
		SourceLstat:     plan.SourceLstat,
		InstalledLstat:  pathLstat(target.targetPath),
	}
	if !options.SkipHooks && target.hookConfig != "" {
		targetReport.HookConfig = filepath.ToSlash(target.hookConfig)
		targetReport.HookDigest, _ = fileDigest(target.hookConfig)
		targetReport.CanonicalPaths["hookConfig"] = vcs.CanonicalPath(target.hookConfig)
		if hookChanged {
			targetReport.HookAction = "CONFIGURED"
		} else {
			targetReport.HookAction = "SKIPPED_UNCHANGED"
		}
	} else if options.SkipHooks {
		targetReport.HookAction = "SKIPPED"
	} else {
		targetReport.HookAction = "NOT_APPLICABLE"
	}
	targetReport.ManagedRuleDigest, _ = fileDigest(target.managedRulePath)
	if controlPath := controlConfigPath(target); controlPath != "" && !options.SkipHooks {
		targetReport.ControlConfig = filepath.ToSlash(controlPath)
		targetReport.ControlDigest, _ = fileDigest(controlPath)
		targetReport.CanonicalPaths["controlConfig"] = vcs.CanonicalPath(controlPath)
		if len(target.controlPaths) > 1 {
			targetReport.ControlConfigs = map[string]string{}
			for _, path := range target.controlPaths {
				digest, _ := fileDigest(path)
				targetReport.ControlConfigs[filepath.ToSlash(path)] = digest
			}
		}
		targetReport.ControlAction = "SKIPPED_UNCHANGED"
		if controlChanged {
			targetReport.ControlAction = "CONFIGURED"
		}
	} else if options.SkipHooks {
		targetReport.ControlAction = "SKIPPED"
	} else {
		targetReport.ControlAction = "NOT_APPLICABLE"
	}
	if target.managedRulePath != "" {
		targetReport.CanonicalPaths["managedRule"] = vcs.CanonicalPath(target.managedRulePath)
		if options.SkipHooks {
			targetReport.ManagedRuleAction = "SKIPPED"
		} else if managedRuleChanged {
			targetReport.ManagedRuleAction = "APPLIED"
		} else {
			targetReport.ManagedRuleAction = "SKIPPED_UNCHANGED"
		}
	} else {
		targetReport.ManagedRuleAction = "NOT_APPLICABLE"
	}
	report.Targets = []InstallTargetReport{targetReport}
	if registryPath == "" {
		return report, nil
	}
	if err := installFault("registry-commit"); err != nil {
		return InstallReport{}, err
	}
	registryDocument := plan.Registry
	runtimeDigest := runtimePackageDigest(installedReceipt.Entries)
	for i, current := range registryDocument.Records {
		if current.Generation == j.Generation && vcs.SamePath(current.Target, record.Target) {
			registryDocument.Records[i].InstalledDigest = installedReceipt.Digest
			registryDocument.Records[i].RuntimeDigest = runtimeDigest
		}
	}
	if err := writeJSONAtomically(j.publicationPayload(plan.HostFiles), registryDocument); err != nil {
		return InstallReport{}, err
	}
	report.RegistryEpoch = registryDocument.Epoch
	report.Targets[0].RegistryRecordID, report.Targets[0].RegistryEpoch = record.ID, registryDocument.Epoch
	report.Targets[0].UpgradeDigest = report.UpgradeDigest
	receipt := report
	receipt.Targets = slices.Clone(report.Targets)
	previous, err := readInstallReceipt(registryPath)
	if err != nil {
		return InstallReport{}, err
	}
	if previous != nil {
		receipt.Targets = append(receipt.Targets, retainedReceiptTargets(report.Targets, previous.Targets, registryDocument.Records)...)
		receipt.ReboundRuns = append(slices.Clone(report.ReboundRuns), activeReboundRuns(previous.ReboundRuns, registryDocument.Records)...)
	}
	if err := j.prepareJSONPublication(j.Receipt, receipt); err != nil {
		return InstallReport{}, err
	}
	bootstrap := BootstrapReceipt{
		Operation: "bootstrap", Accepted: true, Registry: filepath.Clean(registryPath),
		Epoch: registryDocument.Epoch, PackageDigest: j.PackageDigest,
		VCSIdentity: vcsIdentity, SourceRoot: filepath.ToSlash(vcs.CanonicalPath(sourceAbs)),
		SourceLstat: plan.SourceLstat, Records: registryDocument.Records,
		ObservedAt: nowReceiptTime(),
	}
	if err := j.prepareJSONPublication(j.Receipts[0], bootstrap); err != nil {
		return InstallReport{}, err
	}
	return report, nil
}
