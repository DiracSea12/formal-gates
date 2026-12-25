package installation

// Package receipts and registry documents own immutable installation identity.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/installation/registry"

	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type PackageReceiptReport struct {
	Root     string            `json:"root"`
	Digest   string            `json:"digest"`
	Entries  []PackageEntry    `json:"entries"`
	Disjoint map[string]string `json:"disjoint,omitempty"`
}

type PackageEntry struct {
	Path     string `json:"path"`
	Mode     uint32 `json:"mode"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	RealPath string `json:"realPath"`
}

// validateCanonicalNamespaceRelations rejects canonical locations that share a
// directory tree. A project root is expected to contain its state, hook files
// and installed runtime; the runtime sibling is expected to contain that
// runtime. All other locations must be disjoint, and sourceRoot is never
// allowed to overlap a destination.
func validateCanonicalNamespaceRelations(paths map[string]string, label string) error {
	names := slices.Sorted(maps.Keys(paths))
	for index, left := range names {
		for _, right := range names[index+1:] {
			if !pathOverlaps(paths[left], paths[right]) || canonicalNamespaceOverlapAllowed(left, right) {
				continue
			}
			return fmt.Errorf("%s canonical path %s overlaps %s", label, left, right)
		}
	}
	return nil
}

func canonicalNamespaceOverlapAllowed(left, right string) bool {
	if left == "sourceRoot" || right == "sourceRoot" {
		return false
	}
	if left == "projectRoot" || right == "projectRoot" {
		return true
	}
	besideRuntime := []string{"target", "stateRoot", "hookConfig", "launcher"}
	return left == "runtimeSibling" && slices.Contains(besideRuntime, right) ||
		right == "runtimeSibling" && slices.Contains(besideRuntime, left)
}

func excludedPackagePath(path string, directory bool) bool {
	parts := strings.Split(filepath.ToSlash(path), "/")
	if parts[0] == ".git" || parts[0] == ".gates" {
		return true
	}
	if directory {
		for _, part := range parts {
			if strings.EqualFold(part, "__pycache__") {
				return true
			}
		}
	}
	return false
}

// PackageReceipt describes the package under root: exactly the files its
// manifest's package_parts declares. Source checkouts, release archives,
// staged copies and installed targets of one package have the same receipt.
func PackageReceipt(root string, disjointFrom ...string) (PackageReceiptReport, error) {
	return treeReceipt(root, declaredPackageFiles, disjointFrom)
}

// installedTreeReceipt describes every file of an install tree, including
// those the installer and the host add beside the package.
func installedTreeReceipt(root string, disjointFrom ...string) (PackageReceiptReport, error) {
	return treeReceipt(root, installedTreeFiles, disjointFrom)
}

// treeReceipt computes a deterministic digest over the listed files. Symlink
// entries are rejected instead of followed, which makes a receipt immutable
// with respect to a mutable development worktree.
func treeReceipt(root string, list func(root string) ([]string, error), disjointFrom []string) (PackageReceiptReport, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return PackageReceiptReport{}, fmt.Errorf("package root %s is a symlink; immutable packages require a real directory", root)
	}
	if !rootInfo.IsDir() {
		return PackageReceiptReport{}, fmt.Errorf("package root is not a directory")
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	files, err := list(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	slices.Sort(files)
	files = slices.Compact(files)
	entries := make([]PackageEntry, 0, len(files))
	for _, path := range files {
		entry, err := packageEntry(root, rootReal, path)
		if err != nil {
			return PackageReceiptReport{}, err
		}
		entries = append(entries, entry)
	}
	receipt := PackageReceiptReport{Root: root, Digest: packageEntriesDigest(entries), Entries: entries}
	if err := receipt.checkDisjoint(rootReal, disjointFrom); err != nil {
		return PackageReceiptReport{}, err
	}
	return receipt, nil
}

func packageEntry(root, rootReal, path string) (PackageEntry, error) {
	relative := filepath.FromSlash(path)
	info, err := os.Lstat(filepath.Join(root, relative))
	if err != nil {
		return PackageEntry{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return PackageEntry{}, fmt.Errorf("package entry %s is a symlink; immutable packages must contain copies", path)
	}
	if !info.Mode().IsRegular() {
		return PackageEntry{}, fmt.Errorf("package entry %s is not a regular file", path)
	}
	digest, err := fileDigest(filepath.Join(root, relative))
	if err != nil {
		return PackageEntry{}, err
	}
	return PackageEntry{Path: path, Mode: uint32(info.Mode().Perm()), Size: info.Size(), SHA256: digest, RealPath: filepath.Join(rootReal, relative)}, nil
}

// declaredPackageFiles expands package_parts. A declared directory carries its
// descendants except build residue and script runtimes; a script belongs to the
// package only when a part names it.
func declaredPackageFiles(root string) ([]string, error) {
	doc, err := loadPackageManifest(root)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, part := range doc.Parts {
		path, directory := strings.CutSuffix(part, "/")
		local := filepath.FromSlash(path)
		if !filepath.IsLocal(local) || local == "." || filepath.ToSlash(filepath.Clean(local)) != path {
			return nil, fmt.Errorf("package_parts entry is not a package-local path: %q", part)
		}
		info, err := os.Lstat(filepath.Join(root, local))
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("package_parts declares %q, which is missing from the package", part)
		}
		if err != nil {
			return nil, err
		}
		if !directory {
			files = append(files, path)
			continue
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("package_parts declares %q as a directory, but it is not a real directory", part)
		}
		contained, err := treeFiles(root, local)
		if err != nil {
			return nil, err
		}
		files = append(files, slices.DeleteFunc(contained, isScriptRuntimeExtension)...)
	}
	return files, nil
}

func installedTreeFiles(root string) ([]string, error) {
	return treeFiles(root, ".")
}

// treeFiles lists the package-relative files below directory. Local version
// control, workflow state and interpreter caches are never package content.
func treeFiles(root, directory string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(filepath.Join(root, directory), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if excludedPackagePath(relative, entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.IsDir() {
			files = append(files, filepath.ToSlash(relative))
		}
		return nil
	})
	return files, err
}

func (receipt *PackageReceiptReport) checkDisjoint(rootReal string, disjointFrom []string) error {
	receipt.Disjoint = map[string]string{}
	for _, other := range disjointFrom {
		if strings.TrimSpace(other) == "" {
			continue
		}
		otherAbs, err := filepath.Abs(other)
		if err != nil {
			return err
		}
		otherReal, err := filepath.EvalSymlinks(otherAbs)
		if err != nil {
			return fmt.Errorf("resolve disjoint path %s: %w", other, err)
		}
		if pathOverlaps(rootReal, otherReal) {
			return fmt.Errorf("package root %s overlaps disallowed path %s", receipt.Root, other)
		}
		receipt.Disjoint[filepath.Clean(otherAbs)] = filepath.Clean(otherReal)
	}
	return nil
}

func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func pathOverlaps(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if os.PathSeparator == '\\' {
		a, b = strings.ToLower(a), strings.ToLower(b)
	}
	within := func(path, parent string) bool {
		rel, err := filepath.Rel(parent, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "."
	}
	return a == b || within(a, b) || within(b, a)
}

const RegistrySchemaVersion = registry.SchemaVersion

type (
	RegistryRecord   = registry.RegistryRecord
	RegistryDocument = registry.Document
)

func LoadRegistry(path string) (RegistryDocument, error) {
	return registry.Load(path)
}

func loadRegistryForCommit(path string) (RegistryDocument, error) {
	doc, err := LoadRegistry(path)
	if os.IsNotExist(err) {
		return RegistryDocument{SchemaVersion: RegistrySchemaVersion, Epoch: 0, Records: []RegistryRecord{}}, nil
	}
	if err != nil {
		return RegistryDocument{}, err
	}
	return doc, nil
}

func commitRegistryRecordsUnlocked(path string, doc RegistryDocument, records []RegistryRecord) (RegistryDocument, error) {
	document, err := prepareRegistryCommit(doc, records)
	if err != nil {
		return RegistryDocument{}, err
	}
	if err := writeJSONAtomically(path, document); err != nil {
		return RegistryDocument{}, err
	}
	return document, nil
}

// prepareRegistryCommit assigns credentials while the registry lock is held.
// Publication and recovery consume the resulting document verbatim.
func prepareRegistryCommit(doc RegistryDocument, records []RegistryRecord) (RegistryDocument, error) {
	replacements := map[string]bool{}
	for _, record := range records {
		replacements[record.ID] = true
	}
	for _, existing := range doc.Records {
		if !replacements[existing.ID] && !validRegistryRecord(existing) {
			return RegistryDocument{}, fmt.Errorf("registry record %q cannot be reconciled", existing.ID)
		}
	}
	doc.Epoch++
	for index := range records {
		record := records[index]
		if strings.TrimSpace(record.ID) == "" {
			return RegistryDocument{}, fmt.Errorf("registry record id is required")
		}
		if record.Status == "" {
			record.Status = "active"
		}
		normalizeRegistryRecord(&record, doc.Epoch)
		if !validRegistryRecord(record) {
			return RegistryDocument{}, fmt.Errorf("registry record %q has incomplete or mismatched canonical target/launcher binding", record.ID)
		}
		replaced := false
		for existing := range doc.Records {
			if doc.Records[existing].ID == record.ID {
				doc.Records[existing] = record
				replaced = true
				break
			}
		}
		if !replaced {
			doc.Records = append(doc.Records, record)
		}
	}
	return doc, nil
}

func validAdmissionRegistryRecord(record RegistryRecord) bool {
	if !validRegistryRecord(record) {
		return false
	}
	return record.Generation != 0 && strings.TrimSpace(record.Lease) != "" &&
		strings.TrimSpace(record.Token) != "" && strings.TrimSpace(record.VCSIdentity) != "" &&
		strings.TrimSpace(record.PackageDigest) != "" && strings.TrimSpace(record.InstalledDigest) != ""
}

func normalizeInstallCredentials(generation *uint64, lease, token *string) {
	if *generation == 0 {
		*generation = 1
	}
	if strings.TrimSpace(*lease) == "" {
		*lease = fmt.Sprintf("lease-%d", *generation)
	}
	if strings.TrimSpace(*token) == "" {
		*token = fmt.Sprintf("token-%d", time.Now().UnixNano())
	}
}

func normalizeRegistryRecord(record *RegistryRecord, generation uint64) {
	if record.Generation == 0 {
		record.Generation = generation
	}
	normalizeInstallCredentials(&record.Generation, &record.Lease, &record.Token)
}

func validRegistryRecord(record RegistryRecord) bool {
	for _, value := range []string{record.ID, record.Scope, record.Host} {
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	for _, path := range []string{record.Target, record.LauncherPath, record.ProjectRoot} {
		if !filepath.IsAbs(path) {
			return false
		}
	}
	if record.Scope != "global" && record.Scope != "project" {
		return false
	}
	return validateCanonicalNamespaceRelations(record.CanonicalPaths(), "registry record") == nil
}

func registryLockPath(path string) string {
	return registry.LockPath(path)
}

// acquireRegistryLock waits for running workflows and readers, whose windows
// are short. Installers exclude each other with the install lock first.
func acquireRegistryLock(path string) (func(), error) {
	return coordination.AcquirePathWaiting(registryLockPath(path), "registry")
}

func writeJSONAtomically(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Publish(path, append(data, '\n'), 0o600, false)
}
