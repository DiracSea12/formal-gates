package validate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
)

// stagedInstallTree is the install coordinator's private candidate. Preparing
// every tree before the first switch lets one journal own the whole install
// operation.
type stagedInstallTree struct {
	Source      string
	Destination string
	Temp        string
	Prepared    PackageReceiptReport
	RuntimeOnly bool
	binary      *os.File
	retired     string
}

func newStagedInstallTree(source, destination string, runtimeOnly bool) stagedInstallTree {
	source = canonicalRegistryPath(source)
	destination = canonicalRegistryPath(destination)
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
	candidate.Prepared = receipt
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
		var err error
		candidate.Prepared, err = PackageReceipt(candidate.Temp, candidate.Source)
		if err != nil {
			return candidate, err
		}
	}
	return candidate, nil
}

func switchPreparedInstallTree(candidate *stagedInstallTree, force bool) error {
	if exists(candidate.Destination) {
		if !force {
			return fmt.Errorf("target already exists: %s; re-run with --force to replace it", candidate.Destination)
		}
		if candidate.retired == "" || exists(candidate.retired) {
			return fmt.Errorf("install tree requires an unused transaction-owned retirement path")
		}
		if candidate.binary != nil {
			if exists(candidate.retired + ".exe") {
				return fmt.Errorf("install binary retirement path already exists: %s", candidate.retired+".exe")
			}
			if err := retireInstallBinary(candidate.binary.Name(), candidate.retired+".exe"); err != nil {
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
		if err := os.Rename(candidate.Destination, candidate.retired); err != nil {
			return err
		}
		if err := installFault("tree-retired"); err != nil {
			return err
		}
	}
	if err := os.Rename(candidate.Temp, candidate.Destination); err != nil {
		return err
	}
	candidate.Temp = ""
	return nil
}

func retiredInstallTreePath(destination, token string) string {
	return destination + ".formal-gates-retired-" + token
}

func discardPreparedInstall(path string, journal outerInstallJournal) error {
	journal.Phase = "committed"
	if err := persistOuterJournal(path, journal); err != nil {
		return err
	}
	return cleanupOuterJournal(path, journal)
}

// Reservations reject existing runtime readers and prevent new executable
// opens until each original name has been retired by its switching owner.
func reserveInstallTrees(candidates []stagedInstallTree) error {
	for index := range candidates {
		binary := filepath.Join(candidates[index].Destination, "bin", nativeBinaryName())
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

func releaseInstallTrees(candidates []stagedInstallTree) {
	for index := range candidates {
		if candidates[index].binary != nil {
			_ = candidates[index].binary.Close()
			candidates[index].binary = nil
		}
	}
}

func verifySwitchedInstallTree(candidate stagedInstallTree) error {
	for _, phase := range []string{"verify-stage:installed-target", "verify-stage:manifest", "verify-stage:realpath", "verify-stage:digest"} {
		if err := installFault(phase); err != nil {
			return err
		}
	}
	installed, err := PackageReceipt(candidate.Destination, candidate.Source)
	if err != nil {
		return fmt.Errorf("switched install package validation failed: %w", err)
	}
	if installed.Digest != candidate.Prepared.Digest {
		return fmt.Errorf("switched install package digest mismatch: prepared %s, installed %s", candidate.Prepared.Digest, installed.Digest)
	}
	if err := validateInstallPackage(candidate.Destination); err != nil {
		return fmt.Errorf("installed package validation failed: %w", err)
	}
	binary := filepath.Join(candidate.Destination, "bin", nativeBinaryName())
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
	data, err := os.ReadFile(filepath.Join(receipt.Root, "formal-gates.manifest.json"))
	if err != nil {
		return nil, err
	}
	var doc manifest
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if !runtimeOnly {
		return receipt.Entries, nil
	}
	selected := make([]PackageEntry, 0)
	for _, entry := range receipt.Entries {
		if manifestContainsPath(doc.Parts, entry.Path, false) && (!isScriptRuntimeExtension(entry.Path) || contains(doc.Parts, entry.Path)) {
			selected = append(selected, entry)
		}
	}
	return selected, nil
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
	data, err := os.ReadFile(filepath.Join(source, "formal-gates.manifest.json"))
	if err != nil {
		return err
	}
	var doc manifest
	if err := json.Unmarshal(data, &doc); err != nil {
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

func publishOuterBinary(journalPath string, journal *outerInstallJournal, source string) error {
	target := journal.Binary.Path
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmpPath := filepath.Join(filepath.Dir(target), fmt.Sprintf(".formal-gates-binary-%d", time.Now().UnixNano()))
	retired := tmpPath + ".retired"
	journal.Staged = append(journal.Staged, tmpPath, retired)
	if err := persistOuterJournal(journalPath, *journal); err != nil {
		return err
	}
	tmp, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := atomicfile.Sync(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return replaceInstallBinary(tmpPath, target, retired)
}

type installRecoveryReceipt struct {
	Operation        string   `json:"operation"`
	Target           string   `json:"target"`
	Phase            string   `json:"interruptedPhase"`
	Recovered        bool     `json:"recovered"`
	Outcome          string   `json:"outcome,omitempty"`
	ObservedFact     string   `json:"observedFact,omitempty"`
	Reconcile        string   `json:"reconcileAction,omitempty"`
	StableDigest     string   `json:"stableDigest,omitempty"`
	VCSIdentity      string   `json:"vcsIdentity,omitempty"`
	PackageDigest    string   `json:"packageDigest,omitempty"`
	InstalledTarget  string   `json:"installedTarget,omitempty"`
	Generation       uint64   `json:"generation,omitempty"`
	Lease            string   `json:"lease,omitempty"`
	Token            string   `json:"token,omitempty"`
	RecoveryReceipt  string   `json:"recoveryReceipt,omitempty"`
	Backup           string   `json:"backup,omitempty"`
	Prepared         bool     `json:"prepared,omitempty"`
	PartialCopy      bool     `json:"partialCopy,omitempty"`
	CopiedComponents []string `json:"copiedComponents,omitempty"`
	ObservedAt       string   `json:"observedAt"`
}

// outerInstallJournal is the only durable install/uninstall undo record.  It
// records every old byte/tree before the first mutation and remains present
// until runtime, launcher, configuration, and registry commit are all durable.
type outerInstallJournal struct {
	Operation        string                `json:"operation"`
	RegistryPath     string                `json:"registryPath"`
	TransactionRoot  string                `json:"transactionRoot"`
	Phase            string                `json:"phase"`
	CreatedAt        string                `json:"createdAt"`
	Registry         outerFileSnapshot     `json:"registry"`
	Receipt          outerFileSnapshot     `json:"receipt"`
	Receipts         []outerFileSnapshot   `json:"receipts,omitempty"`
	Targets          []outerTargetSnapshot `json:"targets"`
	Release          outerTreeSnapshot     `json:"release"`
	Binary           outerFileSnapshot     `json:"binary"`
	Staged           []string              `json:"staged,omitempty"`
	VCSIdentity      string                `json:"vcsIdentity,omitempty"`
	PackageDigest    string                `json:"packageDigest,omitempty"`
	InstalledTarget  string                `json:"installedTarget,omitempty"`
	PartialCopy      bool                  `json:"partialCopy,omitempty"`
	CopiedComponents []string              `json:"copiedComponents,omitempty"`
	Generation       uint64                `json:"generation,omitempty"`
	Lease            string                `json:"lease,omitempty"`
	Token            string                `json:"token,omitempty"`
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
	TargetPath      string            `json:"targetPath"`
	HookPath        string            `json:"hookPath,omitempty"`
	HookStatePath   string            `json:"hookStatePath,omitempty"`
	RulePath        string            `json:"rulePath,omitempty"`
	ResourcePath    string            `json:"resourcePath,omitempty"`
	ResourceExisted bool              `json:"resourceExisted,omitempty"`
	ResourceMode    uint32            `json:"resourceMode,omitempty"`
	Tree            outerTreeSnapshot `json:"tree"`
	Hook            outerFileSnapshot `json:"hook"`
	HookState       outerFileSnapshot `json:"hookState"`
	Rule            outerFileSnapshot `json:"rule"`
	Control         outerFileSnapshot `json:"control"`
}

func installOuterJournalPath(registryPath string) string {
	return filepath.Clean(registryPath) + ".transaction.json"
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
	if err := writeAtomic(snapshot.Backup, data, info.Mode().Perm()); err != nil {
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
	return writeAtomic(snapshot.Path, data, mode)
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
	return publishOuterBinary(path, journal, snapshot.Backup)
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
		planned := contains(journal.Staged, retiredInstallTreePath(journal.Release.Path, journal.Token))
		for _, target := range journal.Targets {
			planned = planned || contains(journal.Staged, retiredInstallTreePath(target.Tree.Path, journal.Token))
		}
		changed := false
		for _, path := range []string{retired, retired + ".exe"} {
			if _, err := os.Lstat(path); err == nil {
				changed = true
			} else if !os.IsNotExist(err) {
				return err
			}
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
		Prepared: journal.Phase == "prepared", PartialCopy: journal.PartialCopy,
		CopiedComponents: append([]string{}, journal.CopiedComponents...),
		RecoveryReceipt:  path + ".failure.json", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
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
	partialCopy := journal.PartialCopy || stagedCopyObserved(journal.Staged)
	copiedComponents := append([]string{}, journal.CopiedComponents...)
	if len(copiedComponents) == 0 {
		copiedComponents = stagedCopyComponents(journal.Staged)
	}
	var firstErr error
	for index := len(journal.Targets) - 1; index >= 0; index-- {
		target := journal.Targets[index]
		if err := restoreOuterTree(path, &journal, target.Tree); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := restoreOuterFile(target.Hook); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := restoreOuterFile(target.HookState); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := restoreOuterFile(target.Rule); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := restoreOuterFile(target.Control); err != nil && firstErr == nil {
			firstErr = err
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
	for _, receipt := range journal.Receipts {
		if err := restoreOuterFile(receipt); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if recovered {
		receipt := installRecoveryReceipt{Operation: journal.Operation, Target: journal.RegistryPath, Phase: journal.Phase, Recovered: true, Outcome: "RECOVERED", ObservedFact: fmt.Sprintf("recovery journal observed at interrupted phase %s", journal.Phase), Reconcile: "restore all outer transaction snapshots", VCSIdentity: journal.VCSIdentity, PackageDigest: journal.PackageDigest, InstalledTarget: journal.InstalledTarget, Prepared: journal.Phase == "prepared", PartialCopy: partialCopy, CopiedComponents: copiedComponents, Generation: journal.Generation, Lease: journal.Lease, Token: journal.Token, RecoveryReceipt: path + ".receipt.json", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		if data, err := os.ReadFile(journal.Registry.Backup); err == nil {
			sum := sha256.Sum256(data)
			receipt.StableDigest = hex.EncodeToString(sum[:])
		}
		if err := writeJSONAtomically(path+".receipt.json", receipt); err != nil {
			return err
		}
	}
	journal.Phase = "committed"
	if err := persistOuterJournal(path, journal); err != nil {
		return err
	}
	return cleanupOuterJournal(path, journal)
}

func cleanupOuterJournal(path string, journal outerInstallJournal) error {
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
			binary := filepath.Join(staged, "bin", nativeBinaryName())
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
		return deferOuterCleanup(path, journal)
	}
	if err := os.RemoveAll(journal.TransactionRoot); err != nil {
		return err
	}
	return os.Remove(path)
}

func markOuterCopyEvidence(journal *outerInstallJournal) {
	journal.PartialCopy = stagedCopyObserved(journal.Staged)
	journal.CopiedComponents = stagedCopyComponents(journal.Staged)
}

func stagedCopyObserved(paths []string) bool {
	for _, path := range paths {
		if !strings.HasPrefix(filepath.Base(path), ".formal-gates-stage-") {
			continue
		}
		entries, err := os.ReadDir(path)
		if err == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}

func stagedCopyComponents(paths []string) []string {
	seen := map[string]bool{}
	for _, root := range paths {
		if !strings.HasPrefix(filepath.Base(root), ".formal-gates-stage-") {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || path == root || entry.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr == nil && rel != "." {
				seen[strings.Split(filepath.ToSlash(rel), "/")[0]] = true
			}
			return nil
		})
	}
	components := make([]string, 0, len(seen))
	for component := range seen {
		components = append(components, component)
	}
	sort.Strings(components)
	return components
}

func cleanupAtomicTemps(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if matches, err := filepath.Glob(filepath.Join(dir, ".state-*.tmp")); err == nil {
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
}

// The returned uninstall fact is consumed only when the current maintenance
// caller exits; recovery must not retire locks before that caller's business.
func reconcileOuterInstallJournal(registryPath string) (bool, error) {
	path := installOuterJournalPath(registryPath)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var journal outerInstallJournal
	if err := json.Unmarshal(data, &journal); err != nil {
		return false, fmt.Errorf("outer recovery journal is invalid: %w", err)
	}
	if filepath.Clean(journal.RegistryPath) != filepath.Clean(registryPath) {
		return false, fmt.Errorf("outer recovery journal registry mismatch: %s", path)
	}
	if journal.Phase == "committed" {
		// The committed state is authoritative; only sweep transaction-owned
		// staging/atomic temporary paths, never restore old snapshots.
		return journal.Operation == "uninstall", cleanupOuterJournal(path, journal)
	}
	return false, restoreOuterJournal(path, journal, true)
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
	configured := canonicalInstallFaultPhase(os.Getenv("FORMAL_GATES_INSTALL_FAULT"))
	if configured == canonicalInstallFaultPhase(phase) {
		return fmt.Errorf("deterministic install fault injected at %s", phase)
	}
	return nil
}

// canonicalInstallFaultPhase normalizes the runtime shorthand to its
// canonical fixture id and trims/lowercases every other input. Each injection
// boundary exposes exactly one canonical fixture id.
func canonicalInstallFaultPhase(phase string) string {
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
	return acquireExclusiveLock(installLockPath(target), "install/uninstall")
}

// LockInstalledPackage serializes gate edits with installation transactions.
func LockInstalledPackage() (func(), error) {
	registry := installRegistryPath(InstallOptions{})
	if registry == "" {
		return nil, fmt.Errorf("UNREGISTERED_INSTALL: stable launcher registry path is unavailable")
	}
	return coordination.AcquirePathWaiting(installLockPath(registry), "installed package edit")
}

// acquireExclusiveLock 复用 coordination.AcquirePath 的跨进程内核文件
// 锁（互斥由内核裁决、持有者死亡自动释放），安装/registry 事务与大包
// copy + smoke 级别的慢事务共享同一实现。
func acquireExclusiveLock(path, description string) (func(), error) {
	return coordination.AcquirePath(path, description)
}

// LockHeldError 与 coordination.LockHeldError 同型：CLI 以该类型输出
// LOCK_HELD 机器码 JSON（operation/path）。
type LockHeldError = coordination.LockHeldError
