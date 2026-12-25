package installation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/installation/registry"
	"formal-gates/internal/prompts"
)

// stagedInstallTree is the install coordinator's private candidate. Preparing
// every tree before the first switch lets one journal own the whole install
// operation.
type stagedInstallTree struct {
	Source      string
	Destination string
	Temp        string
	Digest      string
	RuntimeOnly bool
	binary      *os.File
	gateUnlock  func()
	Retired     string
}

func newStagedInstallTree(source, destination string, runtimeOnly bool) stagedInstallTree {
	source = vcs.CanonicalPath(source)
	destination = vcs.CanonicalPath(destination)
	return stagedInstallTree{Source: source, Destination: destination, Temp: filepath.Join(filepath.Dir(destination), fmt.Sprintf(".formal-gates-stage-%d", time.Now().UnixNano())), RuntimeOnly: runtimeOnly}
}

func prepareInstallTree(candidate stagedInstallTree, source PackageReceiptReport) (stagedInstallTree, error) {
	if err := os.MkdirAll(filepath.Dir(candidate.Destination), 0o700); err != nil {
		return stagedInstallTree{}, err
	}
	entries, err := selectInstallPackageFiles(source, candidate.RuntimeOnly)
	if err != nil {
		return stagedInstallTree{}, err
	}
	if err := copyInstallPackageFiles(candidate.Source, candidate.Temp, entries); err != nil {
		return stagedInstallTree{}, err
	}
	receipt, err := PackageReceipt(candidate.Temp, candidate.Source)
	if err != nil {
		_ = os.RemoveAll(candidate.Temp)
		return stagedInstallTree{}, fmt.Errorf("prepared install package validation failed: %w", err)
	}
	if !sameInstallPackageFiles(entries, receipt.Entries) {
		_ = os.RemoveAll(candidate.Temp)
		return stagedInstallTree{}, fmt.Errorf("prepared install package differs from source package")
	}
	candidate.Digest = receipt.Digest
	return candidate, nil
}

func preserveStagedPrompts(candidate stagedInstallTree, prompts preservedPrompts) (stagedInstallTree, error) {
	for _, entry := range prompts.entries {
		path := filepath.FromSlash(entry.Path)
		if err := copyFile(filepath.Join(candidate.Destination, path), filepath.Join(candidate.Temp, path), os.FileMode(entry.Mode)); err != nil {
			return candidate, err
		}
	}
	for _, path := range prompts.deleted {
		if err := os.Remove(filepath.Join(candidate.Temp, filepath.FromSlash(path))); err != nil {
			return candidate, err
		}
	}
	if len(prompts.entries) != 0 || len(prompts.deleted) != 0 {
		receipt, err := PackageReceipt(candidate.Temp, candidate.Source)
		if err != nil {
			return candidate, err
		}
		candidate.Digest = receipt.Digest
	}
	return candidate, nil
}

func switchPreparedInstallTree(candidate *stagedInstallTree, force bool) error {
	if exists(candidate.Destination) {
		if !force {
			return fmt.Errorf("target already exists: %s; re-run with --force to replace it", candidate.Destination)
		}
		if candidate.Retired == "" || exists(candidate.Retired) {
			return fmt.Errorf("install tree requires an unused transaction-owned retirement path")
		}
		if candidate.binary != nil {
			if exists(candidate.Retired + ".exe") {
				return fmt.Errorf("install binary retirement path already exists: %s", candidate.Retired+".exe")
			}
			if err := retireInstallBinary(candidate.binary.Name(), candidate.Retired+".exe"); err != nil {
				return err
			}
			if err := candidate.binary.Close(); err != nil {
				return err
			}
			candidate.binary = nil
			if err := installFault("binary-retired"); err != nil {
				return err
			}
		}
		if err := os.Rename(candidate.Destination, candidate.Retired); err != nil {
			return err
		}
		if err := installFault("tree-retired"); err != nil {
			return err
		}
	}
	if err := os.Rename(candidate.Temp, candidate.Destination); err != nil {
		return err
	}
	return nil
}

func retiredInstallTreePath(destination, token string) string {
	return destination + ".formal-gates-retired-" + token
}

func discardPreparedInstall(path string, journal outerInstallJournal) error {
	journal.Phase = "committed"
	journal.ReleaseToRetire = ""
	if err := persistOuterJournal(path, journal); err != nil {
		return err
	}
	return cleanupOuterJournal(path, journal)
}

// Reservations reject existing runtime readers and prevent new executable
// opens until each original name has been retired by its switching owner.
func reserveInstallTrees(candidates []stagedInstallTree) error {
	for index := range candidates {
		destination := candidates[index].Destination
		if err := reserveInstallDirectory(destination); err != nil {
			if installBinaryInUse(destination, err) {
				return fmt.Errorf("INSTALL_DEFERRED: installed directory is in use; retain the original package until its readers exit: %w", err)
			}
			return err
		}
		binary := filepath.Join(destination, "bin", NativeBinaryName())
		reserved, err := reserveInstallBinary(binary)
		if err != nil {
			if installBinaryInUse(binary, err) {
				return fmt.Errorf("INSTALL_DEFERRED: installed executable is in use; retain the original package and retry after it is released: %w", err)
			}
			return err
		}
		candidates[index].binary = reserved
	}
	return nil
}

// Compatible upgrades retry reservations without the registry write window,
// allowing existing readers to finish their admitted work before exiting.
func waitForInstallTrees(options InstallOptions, candidates []stagedInstallTree, runs []app.InstallationRun) error {
	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	announced := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := reserveInstallTrees(candidates)
		for i := range candidates {
			if err != nil || !candidates[i].RuntimeOnly || !exists(candidates[i].Destination) {
				continue
			}
			var path string
			path, err = prompts.PackageGateLockPath(candidates[i].Destination)
			if err == nil {
				candidates[i].gateUnlock, err = coordination.AcquirePath(path, "installation gate publication")
			}
		}
		if err == nil {
			return nil
		}
		releaseInstallTrees(candidates)
		var held *coordination.LockHeldError
		var failure *os.PathError
		occupied := ""
		if errors.As(err, &held) {
			occupied = held.Path
		} else if errors.As(err, &failure) && installBinaryInUse(failure.Path, err) {
			occupied = failure.Path
		}
		if !options.UpgradeRuns || occupied == "" {
			return err
		}
		if !announced {
			fmt.Fprintln(os.Stderr, "INSTALL_WAITING: 等待安装读者释放后自动继续；当前安装及 run 保留。占用路径：", occupied)
			for _, run := range runs {
				fmt.Fprintln(os.Stderr, "受影响 run：", run.RunID, run.Path)
				workers, err := app.InstallationPendingWorkers(run)
				if err != nil {
					fmt.Fprintln(os.Stderr, "工作者信息暂不可读：", err)
					continue
				}
				for _, worker := range workers {
					fmt.Fprintln(os.Stderr, "待完成工作者：", worker.Task, worker.ActionID, worker.AttemptID)
				}
			}
			fmt.Fprintln(os.Stderr, "运行中的工作结束或宿主服务退出后可释放；释放时间由原工作决定，取消本次等待不会更改安装。")
			announced = true
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func releaseInstallTrees(candidates []stagedInstallTree) {
	for index := range candidates {
		if candidates[index].binary != nil {
			_ = candidates[index].binary.Close()
			candidates[index].binary = nil
		}
		if candidates[index].gateUnlock != nil {
			candidates[index].gateUnlock()
			candidates[index].gateUnlock = nil
		}
	}
}

func verifySwitchedInstallTree(candidate stagedInstallTree) error {
	for _, phase := range []string{"verify-stage:installed-target", "verify-stage:manifest", "verify-stage:realpath", "verify-stage:digest"} {
		if err := installFault(phase); err != nil {
			return err
		}
	}
	installed, err := validateInstallPackage(candidate.Destination, candidate.Source)
	if err != nil {
		return fmt.Errorf("switched install package validation failed: %w", err)
	}
	if installed.Digest != candidate.Digest {
		return fmt.Errorf("switched install package digest mismatch: prepared %s, installed %s", candidate.Digest, installed.Digest)
	}
	binary := filepath.Join(candidate.Destination, "bin", NativeBinaryName())
	if err := runInstalledBinarySmoke(binary); err != nil {
		return fmt.Errorf("installed binary smoke failed: %w", err)
	}
	return nil
}

// PackageReceipt owns the immutable input set. The package manifest selects
// which of those files belong in a host installation.
func installPackageFiles(source string, runtimeOnly bool) ([]PackageEntry, error) {
	receipt, err := PackageReceipt(source)
	if err != nil {
		return nil, err
	}
	return selectInstallPackageFiles(receipt, runtimeOnly)
}

func selectInstallPackageFiles(receipt PackageReceiptReport, runtimeOnly bool) ([]PackageEntry, error) {
	doc, err := loadPackageManifest(receipt.Root)
	if err != nil {
		return nil, err
	}
	if !runtimeOnly {
		return receipt.Entries, nil
	}
	selected := make([]PackageEntry, 0)
	for _, entry := range receipt.Entries {
		if manifestContainsPath(doc.Parts, entry.Path, false) && (!isScriptRuntimeExtension(entry.Path) || slices.Contains(doc.Parts, entry.Path)) {
			selected = append(selected, entry)
		}
	}
	return selected, nil
}

// Installed identity covers the declared package and installer-owned host
// files. The observed receipt also carries host-created runtime files for
// project discovery; those files are not published package inputs.
func installedPackageReceipt(root, host string, disjointFrom ...string) (observed, identity PackageReceiptReport, err error) {
	observed, err = PackageReceipt(root, disjointFrom...)
	if err != nil {
		return observed, identity, err
	}
	identity, err = installedPackageIdentity(observed, host)
	return observed, identity, err
}

func installedPackageIdentity(receipt PackageReceiptReport, host string) (PackageReceiptReport, error) {
	doc, err := loadPackageManifest(receipt.Root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	adapter, err := platformAdapterFor(host)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	for path := range adapter.hook.generatedFiles {
		doc.Parts = append(doc.Parts, path)
	}
	for _, driver := range adapter.hook.drivers {
		doc.Parts = append(doc.Parts, driver.target)
	}
	owned := make([]PackageEntry, 0, len(receipt.Entries))
	for _, entry := range receipt.Entries {
		if manifestContainsPath(doc.Parts, entry.Path, false) {
			owned = append(owned, entry)
		}
	}
	receipt.Entries = owned
	receipt.Digest = packageEntriesDigest(owned)
	return receipt, nil
}

func sameInstallPackageFiles(expected, actual []PackageEntry) bool {
	if len(expected) != len(actual) {
		return false
	}
	for index, entry := range expected {
		observed := actual[index]
		entry.RealPath, observed.RealPath = "", ""
		if entry != observed {
			return false
		}
	}
	return true
}

func copyInstallPackageFiles(source, target string, entries []PackageEntry) error {
	if err := os.MkdirAll(target, 0o700); err != nil {
		return err
	}
	doc, err := loadPackageManifest(source)
	if err != nil {
		return err
	}
	// Declared empty directories are package shape; file receipts own bytes.
	for _, part := range doc.Parts {
		local := filepath.FromSlash(strings.TrimSuffix(part, "/"))
		if !filepath.IsLocal(local) || local == "." || filepath.ToSlash(filepath.Clean(local)) != strings.TrimSuffix(part, "/") {
			return fmt.Errorf("manifest package part is not a package-local path: %q", part)
		}
		if strings.HasSuffix(part, "/") && !excludedPackagePath(strings.TrimSuffix(part, "/"), true) {
			if err := os.MkdirAll(filepath.Join(target, filepath.FromSlash(part)), 0o700); err != nil {
				return err
			}
		}
	}
	runtimeFaultChecked := false
	for _, entry := range entries {
		relative := filepath.FromSlash(entry.Path)
		if err := copyFile(filepath.Join(source, relative), filepath.Join(target, relative), os.FileMode(entry.Mode)); err != nil {
			return err
		}
		if err := installFault("copy-component:" + entry.Path); err != nil {
			return err
		}
		topLevel := strings.Split(entry.Path, "/")[0]
		if topLevel != entry.Path {
			if err := installFault("copy-component:" + topLevel); err != nil {
				return err
			}
		}
		if !runtimeFaultChecked {
			runtimeFaultChecked = true
			if err := installFault("copy-component:runtime"); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyTreeImmutable(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(target, 0o700)
		}
		if rel == ".git" || rel == ".gates" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if entry.Name() == "__pycache__" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(target, rel), 0o700)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("release entry %s is not an immutable regular file", filepath.ToSlash(rel))
		}
		if err := copyFile(path, filepath.Join(target, rel), info.Mode()); err != nil {
			return err
		}
		return nil
	})
}

// copyTreeForBackup snapshots installed trees as bytes.  Installed trees may
// contain prompt/gate symlinks, which are valid runtime state but are not
// valid immutable release input.  Following those links only while making the
// transaction's private undo copy lets a normal upgrade retain rollback
// coverage without reintroducing symlinks into the new package.
func copyTreeForBackup(source, target string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("backup source is not a directory: %s", source)
	}
	return copyBackupDirectory(source, target)
}

func copyBackupDirectory(source, target string) error {
	if err := os.MkdirAll(target, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" || entry.Name() == ".gates" || (entry.IsDir() && entry.Name() == "__pycache__") {
			continue
		}
		from := filepath.Join(source, entry.Name())
		to := filepath.Join(target, entry.Name())
		info, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, statErr := os.Stat(from)
			if statErr != nil {
				return statErr
			}
			if resolved.IsDir() {
				if err := copyBackupDirectory(from, to); err != nil {
					return err
				}
			} else if resolved.Mode().IsRegular() {
				if err := copyFile(from, to, resolved.Mode()); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("backup entry %s is not a regular file or directory", filepath.ToSlash(filepath.Join(filepath.Base(source), entry.Name())))
			}
			continue
		}
		if info.IsDir() {
			if err := copyBackupDirectory(from, to); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("backup entry %s is not a regular file", filepath.ToSlash(entry.Name()))
		}
		if err := copyFile(from, to, info.Mode()); err != nil {
			return err
		}
	}
	return nil
}

// validateBinaryFormat rejects a regular file that cannot be executed by any
// supported release platform.  Checking only “regular file” lets a truncated
// download or a text payload pass package validation and fail much later when
// the host invokes the installed hook.  Scripts are accepted only when they
// carry a shebang; native binaries are identified by their stable container
// magic for ELF, Mach-O (including fat binaries), or PE.
func validateBinaryFormat(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("native binary must be an immutable regular file: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) >= 2 && data[0] == '#' && data[1] == '!' {
		return nil
	}
	if len(data) >= 4 {
		magic := string(data[:4])
		if magic == "\x7fELF" || magic == "\xfe\xed\xfa\xce" || magic == "\xce\xfa\xed\xfe" ||
			magic == "\xfe\xed\xfa\xcf" || magic == "\xcf\xfa\xed\xfe" ||
			magic == "\xca\xfe\xba\xbe" || magic == "\xbe\xba\xfe\xca" ||
			(data[0] == 'M' && data[1] == 'Z') {
			return nil
		}
	}
	return fmt.Errorf("native binary has an unrecognized executable format: %s", path)
}

func snapshotTargetFiles(target installTarget, root string) (outerTargetSnapshot, error) {
	tree, err := snapshotInstallTree(target.targetPath, filepath.Join(root, "runtime"))
	if err != nil {
		return outerTargetSnapshot{}, err
	}
	snapshot := outerTargetSnapshot{TargetPath: target.targetPath, HookPath: target.hookConfig, RulePath: target.managedRulePath, Tree: outerTreeFromBackup(tree)}
	if adapter, err := platformAdapterFor(target.host); err == nil && adapter.hookStatePath != nil && target.hookConfig != "" {
		snapshot.HookStatePath = adapter.hookStatePath(target.hookConfig)
	}
	for _, file := range []struct {
		path, name  string
		destination *outerFileSnapshot
	}{
		{target.hookConfig, "hook", &snapshot.Hook}, {target.managedRulePath, "rule", &snapshot.Rule},
		{snapshot.HookStatePath, "hook-state", &snapshot.HookState},
	} {
		*file.destination, err = snapshotOuterFile(file.path, filepath.Join(root, file.name+".before"))
		if err != nil {
			return outerTargetSnapshot{}, err
		}
	}
	for i, path := range controlConfigPaths(target) {
		file, err := snapshotOuterFile(path, filepath.Join(root, fmt.Sprintf("control-%d.before", i)))
		if err != nil {
			return outerTargetSnapshot{}, err
		}
		snapshot.Controls = append(snapshot.Controls, file)
	}
	return snapshot, nil
}

// lockOuterTransaction serializes maintenance and reconciles its journal before
// new snapshots. Separate releases let upgrades retain maintenance ownership
// while opening the registry write window for existing workers.
func lockOuterTransaction(registryPath, removingTarget string) (func(), func(), installRecovery, error) {
	installUnlock, err := acquireInstallLock(registryPath)
	if err != nil {
		return nil, nil, installRecovery{}, err
	}
	registryUnlock, recovered, err := recoverInstallationRegistry(registryPath, removingTarget, false)
	if err != nil {
		installUnlock()
		return nil, nil, recovered, err
	}
	return installUnlock, registryUnlock, recovered, nil
}

func beginOuterTransaction(operation, registry, target string) (string, outerInstallJournal, error) {
	parent := filepath.Dir(registry)
	if parent == "." || parent == "" {
		parent = filepath.Dir(target)
	}
	for !exists(parent) {
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}
	root, err := os.MkdirTemp(parent, ".formal-gates-transaction-")
	if err != nil {
		return "", outerInstallJournal{}, err
	}
	path := installOuterJournalPath(registry)
	journal := outerInstallJournal{Operation: operation, RegistryPath: registry, TransactionRoot: root, Phase: "intent", CreatedAt: nowReceiptTime()}
	if err := inheritOuterCleanup(path, &journal); err != nil {
		os.RemoveAll(root)
		return "", outerInstallJournal{}, err
	}
	return path, journal, nil
}

func publishOuterBinary(journalPath string, journal *outerInstallJournal, source, stage, digest string) error {
	retired := stage + ".retired"
	if !slices.Contains(journal.Staged, stage) {
		journal.Staged = append(journal.Staged, stage, retired)
		if err := persistOuterJournal(journalPath, *journal); err != nil {
			return err
		}
	}
	if existing, err := fileDigest(stage); os.IsNotExist(err) {
		body, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(body)) != digest {
			return installPublicationConflict{source}
		}
		info, err := os.Stat(source)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(stage), 0700); err != nil {
			return err
		}
		if err := atomicfile.Publish(stage, body, info.Mode().Perm(), true); err != nil {
			return err
		}
	} else if err != nil || existing != digest {
		return installPublicationConflict{stage}
	}
	return replaceInstallBinary(stage, journal.Binary.Path, retired)
}

type installRecoveryReceipt struct {
	Operation       string `json:"operation"`
	Target          string `json:"target"`
	Phase           string `json:"interruptedPhase"`
	Recovered       bool   `json:"recovered"`
	Outcome         string `json:"outcome,omitempty"`
	ObservedFact    string `json:"observedFact,omitempty"`
	Reconcile       string `json:"reconcileAction,omitempty"`
	StableDigest    string `json:"stableDigest,omitempty"`
	VCSIdentity     string `json:"vcsIdentity,omitempty"`
	PackageDigest   string `json:"packageDigest,omitempty"`
	InstalledTarget string `json:"installedTarget,omitempty"`
	Generation      uint64 `json:"generation,omitempty"`
	Lease           string `json:"lease,omitempty"`
	Token           string `json:"token,omitempty"`
	RecoveryReceipt string `json:"recoveryReceipt,omitempty"`
	Backup          string `json:"backup,omitempty"`
	Prepared        bool   `json:"prepared,omitempty"`

	ObservedAt string `json:"observedAt"`
}

// outerInstallJournal is the only durable install/uninstall undo record.  It
// records every old byte/tree before the first mutation and remains present
// until runtime, launcher, configuration, and registry commit are all durable.
type outerInstallJournal struct {
	Operation       string                `json:"operation"`
	RegistryPath    string                `json:"registryPath"`
	TransactionRoot string                `json:"transactionRoot"`
	Phase           string                `json:"phase"`
	CreatedAt       string                `json:"createdAt"`
	Registry        outerFileSnapshot     `json:"registry"`
	Receipt         outerFileSnapshot     `json:"receipt"`
	RunBindings     []outerFileSnapshot   `json:"runBindings,omitempty"`
	Publication     []outerFileSnapshot   `json:"publication,omitempty"`
	PreparedInstall *preparedInstall      `json:"preparedInstall,omitempty"`
	Receipts        []outerFileSnapshot   `json:"receipts,omitempty"`
	Targets         []outerTargetSnapshot `json:"targets"`
	Release         outerTreeSnapshot     `json:"release"`
	ReleaseToRetire string                `json:"releaseToRetire,omitempty"`
	Binary          outerFileSnapshot     `json:"binary"`
	Staged          []string              `json:"staged,omitempty"`
	VCSIdentity     string                `json:"vcsIdentity,omitempty"`
	PackageDigest   string                `json:"packageDigest,omitempty"`
	InstalledTarget string                `json:"installedTarget,omitempty"`

	Generation uint64 `json:"generation,omitempty"`
	Lease      string `json:"lease,omitempty"`
	Token      string `json:"token,omitempty"`
}

type outerTreeSnapshot struct {
	Path    string `json:"path"`
	Backup  string `json:"backup"`
	Existed bool   `json:"existed"`
}

type outerFileSnapshot struct {
	Path       string `json:"path"`
	Backup     string `json:"backup"`
	Existed    bool   `json:"existed"`
	Mode       uint32 `json:"mode,omitempty"`
	Kind       string `json:"kind,omitempty"`
	LinkTarget string `json:"linkTarget,omitempty"`
}

type outerTargetSnapshot struct {
	TargetPath      string              `json:"targetPath"`
	HookPath        string              `json:"hookPath,omitempty"`
	HookStatePath   string              `json:"hookStatePath,omitempty"`
	RulePath        string              `json:"rulePath,omitempty"`
	ResourcePath    string              `json:"resourcePath,omitempty"`
	ResourceExisted bool                `json:"resourceExisted,omitempty"`
	ResourceMode    uint32              `json:"resourceMode,omitempty"`
	Tree            outerTreeSnapshot   `json:"tree"`
	Hook            outerFileSnapshot   `json:"hook"`
	HookState       outerFileSnapshot   `json:"hookState"`
	Rule            outerFileSnapshot   `json:"rule"`
	Control         *outerFileSnapshot  `json:"control,omitempty"`
	Controls        []outerFileSnapshot `json:"controls,omitempty"`
}

func installOuterJournalPath(registryPath string) string {
	return registry.TransactionPath(registryPath)
}

func (journal *outerInstallJournal) preparePublication(before outerFileSnapshot, data []byte) error {
	return journal.preparePublicationMode(before, data, 0600)
}

func (journal *outerInstallJournal) preparePublicationMode(before outerFileSnapshot, data []byte, mode os.FileMode) error {
	if err := atomicfile.Publish(journal.publicationPayload(len(journal.Publication)), data, mode, false); err != nil {
		return err
	}
	journal.Publication = append(journal.Publication, before)
	return nil
}

func (journal *outerInstallJournal) prepareJSONPublication(before outerFileSnapshot, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return journal.preparePublication(before, append(data, '\n'))
}

func (journal outerInstallJournal) publicationPayload(index int) string {
	return filepath.Join(journal.TransactionRoot, fmt.Sprintf("publication-%d", index))
}

func finishInstallPublication(path string, journal outerInstallJournal) error {
	first := 0
	if journal.PreparedInstall != nil {
		first = journal.PreparedInstall.HostFiles
	}
	if err := publishInstallFiles(journal, first, len(journal.Publication)); err != nil {
		return err
	}
	journal.Phase = "committed"
	if err := persistOuterJournal(path, journal); err != nil {
		return err
	}
	return cleanupOuterJournal(path, journal)
}

type installPublicationConflict struct{ path string }

func (err installPublicationConflict) Error() string {
	return "installation publication conflicts with changed file: " + err.path
}

func publishInstallFiles(journal outerInstallJournal, first, last int) error {
	for index := first; index < last; index++ {
		if err := publishInstallFile(journal.Publication[index], journal.publicationPayload(index)); err != nil {
			return err
		}
	}
	return nil
}

func publishInstallFile(before outerFileSnapshot, payload string) error {
	data, err := os.ReadFile(payload)
	if err != nil {
		return err
	}
	unchanged, applied, err := matchInstallBytes(before, data)
	if err != nil || applied {
		return err
	}
	if !unchanged {
		return installPublicationConflict{before.Path}
	}
	if err := os.MkdirAll(filepath.Dir(before.Path), 0700); err != nil {
		return err
	}
	payloadInfo, err := os.Stat(payload)
	if err != nil {
		return err
	}
	return atomicfile.Publish(before.Path, data, payloadInfo.Mode().Perm(), false)
}

func matchInstallFile(before outerFileSnapshot, payload string) (bool, bool, error) {
	if payload == "" {
		return matchInstallBytes(before, nil)
	}
	data, err := os.ReadFile(payload)
	if err != nil {
		return false, false, err
	}
	return matchInstallBytes(before, data)
}

func matchInstallBytes(file outerFileSnapshot, data []byte) (before, after bool, err error) {
	info, err := os.Lstat(file.Path)
	if os.IsNotExist(err) {
		return !file.Existed, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if file.Kind == "symlink" && info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(file.Path)
		if err != nil || link != file.LinkTarget {
			return false, false, err
		}
	} else if !info.Mode().IsRegular() {
		return false, false, nil
	}
	current, err := os.ReadFile(file.Path)
	if err != nil {
		return false, false, err
	}
	if data != nil && info.Mode().IsRegular() && bytes.Equal(current, data) {
		return false, true, nil
	}
	if !file.Existed || file.Kind == "regular" && !info.Mode().IsRegular() || file.Kind == "symlink" && info.Mode()&os.ModeSymlink == 0 {
		return false, false, nil
	}
	original, err := os.ReadFile(file.Backup)
	if os.IsNotExist(err) && file.Kind == "symlink" && data == nil {
		return true, false, nil
	}
	return bytes.Equal(original, current), false, err
}

func snapshotOuterFile(path, backup string) (outerFileSnapshot, error) {
	if strings.TrimSpace(path) == "" {
		return outerFileSnapshot{}, nil
	}
	snapshot := outerFileSnapshot{Path: filepath.Clean(path), Backup: filepath.Clean(backup)}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		linkTarget, readlinkErr := os.Readlink(path)
		if readlinkErr != nil {
			return snapshot, readlinkErr
		}
		snapshot.Existed = true
		snapshot.Kind = "symlink"
		snapshot.LinkTarget = linkTarget
		return snapshot, nil
	}
	if !info.Mode().IsRegular() {
		return snapshot, fmt.Errorf("cannot back up non-regular install file: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshot, err
	}
	if err := os.MkdirAll(filepath.Dir(snapshot.Backup), 0o700); err != nil {
		return snapshot, err
	}
	if err := atomicfile.Publish(snapshot.Backup, data, info.Mode().Perm(), false); err != nil {
		return snapshot, err
	}
	snapshot.Existed = true
	snapshot.Mode = uint32(info.Mode().Perm())
	snapshot.Kind = "regular"
	return snapshot, nil
}

func restoreOuterFile(snapshot outerFileSnapshot) error {
	if strings.TrimSpace(snapshot.Path) == "" {
		return nil
	}
	if !snapshot.Existed {
		if err := os.Remove(snapshot.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if snapshot.Kind == "symlink" {
		if current, err := os.Lstat(snapshot.Path); err == nil {
			if current.IsDir() && current.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("cannot replace directory while restoring launcher symlink: %s", snapshot.Path)
			}
			if err := os.Remove(snapshot.Path); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		return os.Symlink(snapshot.LinkTarget, snapshot.Path)
	}
	data, err := os.ReadFile(snapshot.Backup)
	if err != nil {
		return err
	}
	mode := os.FileMode(snapshot.Mode)
	if mode == 0 {
		mode = 0o600
	}
	return atomicfile.Publish(snapshot.Path, data, mode, false)
}

func restoreOuterBinary(path string, journal *outerInstallJournal) error {
	snapshot := journal.Binary
	if snapshot.Path == "" {
		return nil
	}
	if !snapshot.Existed {
		return retireOuterBinary(path, journal)
	}
	if snapshot.Kind == "symlink" {
		if err := removeInstallBinary(snapshot.Path); err != nil {
			return err
		}
		return os.Symlink(snapshot.LinkTarget, snapshot.Path)
	}
	original, err := fileDigest(snapshot.Backup)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(snapshot.Path); err == nil && info.Mode().IsRegular() && uint32(info.Mode().Perm()) == snapshot.Mode {
		current, err := fileDigest(snapshot.Path)
		if err != nil || current == original {
			return err
		}
	}
	stage := filepath.Join(filepath.Dir(snapshot.Path), fmt.Sprintf(".formal-gates-binary-%d", time.Now().UnixNano()))
	return publishOuterBinary(path, journal, snapshot.Backup, stage, original)
}

func retireOuterBinary(path string, journal *outerInstallJournal) error {
	retired := filepath.Join(filepath.Dir(journal.Binary.Path), fmt.Sprintf(".formal-gates-binary-%d.retired", time.Now().UnixNano()))
	journal.Staged = append(journal.Staged, retired)
	if err := persistOuterJournal(path, *journal); err != nil {
		return err
	}
	return retireInstallBinary(journal.Binary.Path, retired)
}

func inheritOuterCleanup(path string, journal *outerInstallJournal) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var previous outerInstallJournal
	if err := json.Unmarshal(data, &previous); err != nil {
		return err
	}
	journal.Staged = append(journal.Staged, previous.Staged...)
	if previous.TransactionRoot != "" {
		journal.Staged = append(journal.Staged, previous.TransactionRoot)
	}
	return nil
}

func outerTreeFromBackup(tree installTreeBackup) outerTreeSnapshot {
	return outerTreeSnapshot{Path: tree.path, Backup: tree.backup, Existed: tree.existed}
}

func restoreOuterTree(journalPath string, journal *outerInstallJournal, snapshot outerTreeSnapshot) error {
	if strings.TrimSpace(snapshot.Path) == "" {
		return nil
	}
	retired := retiredInstallTreePath(snapshot.Path, journal.Token)
	if journal.Operation == "install" {
		planned := slices.Contains(journal.Staged, retiredInstallTreePath(journal.Release.Path, journal.Token))
		for _, target := range journal.Targets {
			planned = planned || slices.Contains(journal.Staged, retiredInstallTreePath(target.Tree.Path, journal.Token))
		}
		changed := false
		for _, path := range []string{retired, retired + ".exe"} {
			if _, err := os.Lstat(path); err == nil {
				changed = true
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		// A retired executable with the original directory still present is the
		// interrupted binary-retirement boundary, not a changed package tree.
		if snapshot.Existed && planned && !exists(retired) && exists(retired+".exe") {
			if err := os.Rename(retired+".exe", filepath.Join(snapshot.Path, "bin", NativeBinaryName())); err != nil {
				return err
			}
			return nil
		}
		if journal.Phase == "intent" || snapshot.Existed && planned && !changed {
			return nil
		}
	}
	// Materialize the complete old tree beside the live path first. Removing the
	// current release before a copy has succeeded can leave prompts/gates or the
	// binary missing when recovery itself encounters an ordinary validation
	// error.
	restoreTemp := fmt.Sprintf("%s.formal-gates-restore-%d", snapshot.Path, time.Now().UnixNano())
	if snapshot.Existed {
		if exists(restoreTemp) {
			return fmt.Errorf("install restore path already exists: %s", restoreTemp)
		}
		journal.Staged = append(journal.Staged, restoreTemp)
		if err := persistOuterJournal(journalPath, *journal); err != nil {
			return err
		}
		if err := copyTreeImmutable(snapshot.Backup, restoreTemp); err != nil {
			return err
		}
	}

	oldPath := fmt.Sprintf("%s.formal-gates-old-%d", snapshot.Path, time.Now().UnixNano())
	oldExists := false
	if _, err := os.Lstat(snapshot.Path); err == nil {
		if exists(oldPath) {
			return fmt.Errorf("install retirement path already exists: %s", oldPath)
		}
		journal.Staged = append(journal.Staged, oldPath)
		if err := persistOuterJournal(journalPath, *journal); err != nil {
			return err
		}
		if err := os.Rename(snapshot.Path, oldPath); err != nil {
			return err
		}
		oldExists = true
	} else if !os.IsNotExist(err) {
		return err
	}
	if !snapshot.Existed {
		return nil
	}
	if err := os.Rename(restoreTemp, snapshot.Path); err != nil {
		if oldExists {
			_ = os.Rename(oldPath, snapshot.Path)
		}
		return err
	}
	return nil
}

func persistOuterJournal(path string, journal outerInstallJournal) error {
	return writeJSONAtomically(path, journal)
}

func outerJournalFailure(path string, journal outerInstallJournal, cause error) error {
	receipt := installRecoveryReceipt{
		Operation: journal.Operation, Target: journal.RegistryPath, Phase: journal.Phase,
		Recovered: true, Outcome: "ROLLED_BACK", ObservedFact: cause.Error(),
		Reconcile:   "restore all target, release, binary, hook, hook-state, managed-rule and registry snapshots",
		VCSIdentity: journal.VCSIdentity, PackageDigest: journal.PackageDigest,
		InstalledTarget: journal.InstalledTarget, Generation: journal.Generation,
		Lease: journal.Lease, Token: journal.Token,
		Prepared:        journal.Phase == "prepared",
		RecoveryReceipt: path + ".failure.json", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if data, err := os.ReadFile(journal.RegistryPath); err == nil {
		sum := sha256.Sum256(data)
		receipt.StableDigest = hex.EncodeToString(sum[:])
	}
	if err := writeJSONAtomically(path+".failure.json", receipt); err != nil {
		return fmt.Errorf("%w (failed to write outer failure receipt: %v)", cause, err)
	}
	return cause
}

func restoreOuterJournal(path string, journal outerInstallJournal, recovered bool) error {
	var firstErr error
	if journal.PreparedInstall != nil {
		firstErr = journal.restorePreparedHostConfig()
	}
	for index := len(journal.Targets) - 1; index >= 0; index-- {
		target := journal.Targets[index]
		if err := restoreOuterTree(path, &journal, target.Tree); err != nil && firstErr == nil {
			firstErr = err
		}
		if journal.PreparedInstall == nil {
			for _, file := range target.configSnapshots() {
				if err := restoreOuterFile(*file); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		if journal.Operation == "uninstall" && target.ResourceExisted && target.ResourcePath != "" {
			if err := os.MkdirAll(target.ResourcePath, os.FileMode(target.ResourceMode)); err != nil && firstErr == nil {
				firstErr = err
			}
			if err := os.Chmod(target.ResourcePath, os.FileMode(target.ResourceMode)); err != nil && firstErr == nil {
				firstErr = err
			}
		} else if !target.ResourceExisted {
			removeEmptyDirectory(target.ResourcePath)
		}
	}
	if err := restoreOuterTree(path, &journal, journal.Release); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := restoreOuterBinary(path, &journal); err != nil && firstErr == nil {
		firstErr = err
	}
	cleanupAtomicTemps(filepath.Dir(journal.RegistryPath))
	if err := restoreOuterFile(journal.Registry); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := restoreOuterFile(journal.Receipt); err != nil && firstErr == nil {
		firstErr = err
	}
	for _, receipt := range append(journal.Receipts, journal.RunBindings...) {
		if err := restoreOuterFile(receipt); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if recovered {
		receipt := installRecoveryReceipt{Operation: journal.Operation, Target: journal.RegistryPath, Phase: journal.Phase, Recovered: true, Outcome: "RECOVERED", ObservedFact: fmt.Sprintf("recovery journal observed at interrupted phase %s", journal.Phase), Reconcile: "restore all outer transaction snapshots", VCSIdentity: journal.VCSIdentity, PackageDigest: journal.PackageDigest, InstalledTarget: journal.InstalledTarget, Prepared: journal.Phase == "prepared", Generation: journal.Generation, Lease: journal.Lease, Token: journal.Token, RecoveryReceipt: path + ".receipt.json", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		if data, err := os.ReadFile(journal.RegistryPath); err == nil {
			sum := sha256.Sum256(data)
			receipt.StableDigest = hex.EncodeToString(sum[:])
		}
		if err := writeJSONAtomically(path+".receipt.json", receipt); err != nil {
			return err
		}
	}
	return discardPreparedInstall(path, journal)
}

func cleanupOuterJournal(path string, journal outerInstallJournal) error {
	if journal.Operation == "uninstall" {
		for _, target := range journal.Targets {
			if target.Tree.Path == "" || exists(target.Tree.Path) {
				continue
			}
			lock, err := prompts.PackageGateLockPath(target.Tree.Path)
			if err != nil {
				return err
			}
			if err := coordination.RetirePath(lock); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return cleanRetiredInstallation(path, journal, true)
}

func cleanRetiredInstallation(path string, journal outerInstallJournal, scheduleOnExit bool) error {
	if err := retireCommittedRelease(path, &journal); err != nil {
		if !scheduleOnExit && installBinaryInUse(journal.ReleaseToRetire, err) {
			return nil
		}
		return err
	}
	deferred := false
	for _, staged := range journal.Staged {
		info, err := os.Lstat(staged)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			binary := filepath.Join(staged, "bin", NativeBinaryName())
			if err := removeInstallBinary(binary); err != nil {
				if installBinaryInUse(binary, err) && validateBinaryFormat(binary) == nil {
					deferred = true
					continue
				}
				return err
			}
			err = os.RemoveAll(staged)
		} else {
			err = removeInstallBinary(staged)
		}
		if err != nil {
			if info.Mode().IsRegular() && installBinaryInUse(staged, err) && validateBinaryFormat(staged) == nil {
				deferred = true
				continue
			}
			return err
		}
	}
	if deferred {
		if scheduleOnExit {
			return deferOuterCleanup(path, journal)
		}
		return nil
	}
	if err := os.RemoveAll(journal.TransactionRoot); err != nil {
		return err
	}
	return os.Remove(path)
}

// Only the transaction-owned name can be inherited by another installation.
func retireCommittedRelease(path string, journal *outerInstallJournal) error {
	source := journal.ReleaseToRetire
	if journal.Phase != "committed" || source == "" {
		return nil
	}
	retired := retiredInstallTreePath(source, journal.Token)
	if _, err := os.Lstat(retired); os.IsNotExist(err) {
		if sourceInfo, err := os.Lstat(source); err == nil && sourceInfo.IsDir() && vcs.CanonicalPath(source) == source {
			if err := os.Rename(source, retired); err != nil {
				return err
			}
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if err != nil {
		return err
	}
	journal.Staged = append(journal.Staged, retired)
	journal.ReleaseToRetire = ""
	return persistOuterJournal(path, *journal)
}

func cleanupAtomicTemps(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if matches, err := filepath.Glob(filepath.Join(dir, ".atomic-*.tmp")); err == nil {
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
}

// The returned uninstall fact is consumed only when the current maintenance
// caller exits; recovery must not retire locks before that caller's business.
type installRecovery struct {
	uninstalled bool
	report      *InstallReport
	options     *InstallOptions
}

// recoverInstallationRegistry enters maintenance in the same gate-to-registry
// order as a live publisher. The retained window can also cover a removal.
func recoverInstallationRegistry(registryPath, removingTarget string, publishingOnly bool) (release func(), recovered installRecovery, err error) {
	path := installOuterJournalPath(registryPath)
	var journal outerInstallJournal
	data, err := os.ReadFile(path)
	hasJournal := err == nil
	if hasJournal {
		if err := json.Unmarshal(data, &journal); err != nil {
			return nil, recovered, fmt.Errorf("outer recovery journal is invalid: %w", err)
		}
		if filepath.Clean(journal.RegistryPath) != filepath.Clean(registryPath) {
			return nil, recovered, fmt.Errorf("outer recovery journal registry mismatch: %s", path)
		}
	} else if !os.IsNotExist(err) {
		return nil, recovered, err
	}
	pending := registry.RecoverablePublication(journal.Phase, journal.PreparedInstall != nil)
	var targets []string
	if removingTarget != "" {
		targets = append(targets, removingTarget)
	}
	preparedTree := pending && journal.Phase != registry.Publishing
	rollbackOrRemoval := !publishingOnly && !pending && (journal.Phase != "committed" || journal.Operation == "uninstall")
	if hasJournal && (preparedTree || rollbackOrRemoval) {
		for _, target := range journal.Targets {
			if target.Tree.Path != "" {
				targets = append(targets, target.Tree.Path)
			}
		}
	}
	paths := make([]string, 0, len(targets))
	for _, target := range targets {
		lock, err := prompts.PackageGateLockPath(target)
		if err != nil {
			return nil, recovered, err
		}
		if exists(target) || exists(lock) {
			paths = append(paths, lock)
		}
	}
	slices.Sort(paths)
	var unlocks []func()
	unlock := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	defer func() {
		if release == nil {
			unlock()
		}
	}()
	for _, path := range slices.Compact(paths) {
		gateUnlock, err := coordination.AcquirePathWaiting(path, "installation gate publication")
		if err != nil {
			return nil, recovered, err
		}
		unlocks = append(unlocks, gateUnlock)
	}
	registryUnlock, err := acquireRegistryLock(registryPath)
	if err != nil {
		return nil, recovered, err
	}
	unlocks = append(unlocks, registryUnlock)
	if hasJournal {
		recovered, err = reconcileOuterInstallJournal(path, journal, publishingOnly, pending)
		if err != nil {
			return nil, recovered, err
		}
	}
	return unlock, recovered, nil
}

func reconcileOuterInstallJournal(path string, journal outerInstallJournal, publishingOnly, pending bool) (installRecovery, error) {
	var recovered installRecovery
	if publishingOnly {
		if !pending {
			if journal.Phase == "committed" && journal.Operation == "install" && launcherInvocationMatches(journal.Binary.Path) {
				return recovered, cleanRetiredInstallation(path, journal, false)
			}
			return recovered, nil
		}
		if !launcherInvocationMatches(journal.Binary.Path) {
			return recovered, fmt.Errorf("UNREGISTERED_INSTALL: resume installation through stable launcher %s", journal.Binary.Path)
		}
	}
	if journal.Phase == registry.Publishing {
		if err := finishInstallPublication(path, journal); err != nil {
			return recovered, err
		}
	} else if pending {
		if _, err := completePreparedInstall(path, &journal); err != nil {
			return recovered, err
		}
	} else if journal.Phase == "committed" {
		recovered.uninstalled = journal.Operation == "uninstall"
		if err := cleanupOuterJournal(path, journal); err != nil {
			return recovered, err
		}
	} else {
		return recovered, restoreOuterJournal(path, journal, true)
	}
	if len(journal.Publication) != 0 && journal.Receipt.Path != "" {
		data, err := os.ReadFile(journal.Receipt.Path)
		if err != nil {
			return recovered, err
		}
		var report InstallReport
		if err := json.Unmarshal(data, &report); err != nil {
			return recovered, err
		}
		recovered.report = &report
		if journal.PreparedInstall != nil {
			recovered.options = &journal.PreparedInstall.Options
			report.ReboundRuns = journal.PreparedInstall.Report.ReboundRuns
		}
	}
	return recovered, nil
}

func resumeInstallPublication(path string) error {
	journal, err := registry.InstallationJournalState(path)
	if err != nil || !journal.Pending && (journal.CleanupLauncher == "" || !launcherInvocationMatches(journal.CleanupLauncher)) {
		return err
	}
	var releaseInstall func()
	if journal.Pending {
		releaseInstall, err = coordination.AcquirePathWaiting(installLockPath(path), "installation publication")
	} else {
		releaseInstall, err = acquireInstallLock(path)
		var held *coordination.LockHeldError
		if errors.As(err, &held) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	defer releaseInstall()
	return reconcileInstallPublication(path)
}

func reconcileInstallPublication(path string) error {
	releaseRegistry, _, err := recoverInstallationRegistry(path, "", true)
	if err != nil {
		return err
	}
	releaseRegistry()
	return nil
}

// ActivateInstallation finishes an already authorized publication before
// workflow startup or advancement asks for the installed binding.
func ActivateInstallation(path string) error {
	if path == "" {
		path = installRegistryPath(InstallOptions{})
	}
	if path == "" {
		return nil
	}
	return resumeInstallPublication(path)
}

// retireUnusedInstallLocks is the maintenance caller's final protected action.
// Registry records remain the sole source of whether the namespace is used.
func retireUnusedInstallLocks(registryPath string) error {
	if _, err := os.Stat(installOuterJournalPath(registryPath)); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	doc, err := LoadRegistry(registryPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && len(doc.Records) != 0 {
		return nil
	}
	if err := coordination.RetirePath(registryLockPath(registryPath)); err != nil {
		return err
	}
	return coordination.RetirePath(installLockPath(registryPath))
}

func installFault(phase string) error {
	configured := CanonicalInstallFaultPhase(os.Getenv("FORMAL_GATES_INSTALL_FAULT"))
	if configured == CanonicalInstallFaultPhase(phase) {
		return fmt.Errorf("deterministic install fault injected at %s", phase)
	}
	return nil
}

// CanonicalInstallFaultPhase normalizes the runtime shorthand to its
// canonical fixture id and trims/lowercases every other input. Each injection
// boundary exposes exactly one canonical fixture id.
func CanonicalInstallFaultPhase(phase string) string {
	normalized := strings.ToLower(strings.TrimSpace(phase))
	if normalized == "runtime" {
		return "copy-component:runtime"
	}
	return normalized
}

func runInstalledBinarySmoke(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("installed binary smoke path is empty")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("installed binary smoke path is not an immutable regular file: %s", path)
	}
	if err := validateBinaryFormat(path); err != nil {
		return err
	}
	command := exec.Command(path, "--version")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w (%s)", path, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func installLockPath(target string) string {
	return filepath.Join(filepath.Dir(target), ".formal-gates-install.lock")
}

func acquireInstallLock(target string) (func(), error) {
	return coordination.AcquirePath(installLockPath(target), "install/uninstall")
}

// LockInstalledPackage serializes gate edits with installation transactions.
func LockInstalledPackage(root, packageRoot string) (EngineAdmission, func(), error) {
	path := installRegistryPath(InstallOptions{})
	if path == "" {
		return EngineAdmission{}, nil, fmt.Errorf("UNREGISTERED_INSTALL: stable launcher registry path is unavailable")
	}
	release, err := coordination.AcquirePathWaiting(installLockPath(path), "installed package edit")
	if err != nil {
		return EngineAdmission{}, nil, err
	}
	if pending, err := registry.PublicationPending(path); err != nil || pending {
		if err == nil {
			err = reconcileInstallPublication(path)
		}
		if err != nil {
			release()
			return EngineAdmission{}, nil, err
		}
	}
	admission, err := ResolveEngineAdmission(root, packageRoot)
	if err != nil {
		release()
		return EngineAdmission{}, nil, err
	}
	return admission, release, nil
}

// LockHeldError 与 coordination.LockHeldError 同型：CLI 以该类型输出
// LOCK_HELD 机器码 JSON（operation/path）。
type LockHeldError = coordination.LockHeldError
