package installation

// Package receipts and registry documents own immutable installation identity.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/installation/registry"

	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const RegistrySchemaVersion = 1

type PackageReceiptReport struct {
	Root                  string            `json:"root"`
	Digest                string            `json:"digest"`
	VCSIdentity           string            `json:"vcsIdentity,omitempty"`
	Entries               []PackageEntry    `json:"entries"`
	Disjoint              map[string]string `json:"disjoint,omitempty"`
	InstalledTarget       string            `json:"installedTarget,omitempty"`
	InstalledTargetDigest string            `json:"installedTargetDigest,omitempty"`
	HookConfigDigest      string            `json:"hookConfigDigest,omitempty"`
	ManagedRuleDigest     string            `json:"managedRuleDigest,omitempty"`
	CanonicalPaths        map[string]string `json:"canonicalPaths,omitempty"`

	PathIdentities map[string]PathLstat `json:"pathIdentities,omitempty"`
}

type PackageEntry struct {
	Path     string `json:"path"`
	Mode     uint32 `json:"mode"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	RealPath string `json:"realPath"`
}

type BaselineReceipt struct {
	VCSIdentity           string            `json:"vcsIdentity"`
	SourceRoot            string            `json:"sourceRoot"`
	PackageDigest         string            `json:"packageDigest"`
	InstalledTarget       string            `json:"installedTarget,omitempty"`
	InstalledTargetDigest string            `json:"installedTargetDigest,omitempty"`
	Disjoint              map[string]string `json:"disjoint,omitempty"`
	HookConfigDigest      string            `json:"hookConfigDigest,omitempty"`
	ManagedRuleDigest     string            `json:"managedRuleDigest,omitempty"`
	PackageManifest       []PackageEntry    `json:"packageManifest,omitempty"`
	CanonicalPaths        map[string]string `json:"canonicalPaths"`

	PathIdentities map[string]PathLstat `json:"pathIdentities"`
}

// BuildBaselineReceipt binds source/package and installed-target identities in
// one reviewable record. Path values are canonicalized before recording, so a
// receipt can prove that the stable driver and candidate namespace are distinct.
func BuildBaselineReceipt(vcsIdentity, sourceRoot, installedTarget string, paths map[string]string) (BaselineReceipt, error) {
	packageManifest, err := PackageReceipt(vcs.CanonicalPath(sourceRoot))
	if err != nil {
		return BaselineReceipt{}, err
	}
	return packageManifest.Baseline(vcsIdentity, installedTarget, paths)
}

// Baseline adds the installed and named-path observations to this source receipt.
func (packageManifest PackageReceiptReport) Baseline(vcsIdentity, installedTarget string, paths map[string]string) (BaselineReceipt, error) {
	sourceAbs := vcs.CanonicalPath(packageManifest.Root)
	receipt := BaselineReceipt{
		VCSIdentity: strings.TrimSpace(vcsIdentity), SourceRoot: sourceAbs,
		PackageDigest: packageManifest.Digest, PackageManifest: packageManifest.Entries,
		CanonicalPaths: map[string]string{"sourceRoot": sourceAbs},
		Disjoint:       map[string]string{},
		PathIdentities: map[string]PathLstat{},
	}
	if strings.TrimSpace(installedTarget) != "" {
		installedAbs, err := filepath.Abs(installedTarget)
		if err != nil {
			return BaselineReceipt{}, err
		}
		installedAbs = vcs.CanonicalPath(installedAbs)
		if pathOverlaps(sourceAbs, installedAbs) {
			return BaselineReceipt{}, fmt.Errorf("baseline source root %s overlaps installed target %s", sourceAbs, installedAbs)
		}
		receipt.InstalledTarget = installedAbs
		installedPackage, packageErr := PackageReceipt(installedAbs, sourceAbs)
		if packageErr != nil {
			return BaselineReceipt{}, packageErr
		}
		receipt.InstalledTargetDigest = installedPackage.Digest
		receipt.Disjoint = installedPackage.Disjoint
		receipt.CanonicalPaths["installedTarget"] = installedAbs
	}
	for name, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return BaselineReceipt{}, err
		}
		realPath := vcs.CanonicalPath(abs)
		if _, err := os.Lstat(realPath); err != nil {
			return BaselineReceipt{}, fmt.Errorf("resolve canonical path %s: %w", path, err)
		}
		receipt.CanonicalPaths[name] = realPath
		if strings.EqualFold(name, "hookConfig") || strings.EqualFold(name, "config") || strings.EqualFold(name, "hook") {
			if !isFile(realPath) {
				return BaselineReceipt{}, fmt.Errorf("hook/config identity is not a regular file: %s", path)
			}
			receipt.HookConfigDigest, err = fileDigest(realPath)
			if err != nil {
				return BaselineReceipt{}, err
			}
		}
		if strings.EqualFold(name, "managedRule") || strings.EqualFold(name, "rule") {
			if !isFile(realPath) {
				return BaselineReceipt{}, fmt.Errorf("managed-rule identity is not a regular file: %s", path)
			}
			receipt.ManagedRuleDigest, err = fileDigest(realPath)
			if err != nil {
				return BaselineReceipt{}, err
			}
		}
	}
	for name, path := range receipt.CanonicalPaths {
		var digest string
		if path == receipt.SourceRoot {
			digest = receipt.PackageDigest
		} else if path == receipt.InstalledTarget {
			digest = receipt.InstalledTargetDigest
		}
		if digest == "" {
			identity, err := pathLstatIdentity(path)
			if err != nil {
				return BaselineReceipt{}, fmt.Errorf("baseline path identity %s: %w", name, err)
			}
			receipt.PathIdentities[name] = identity
			continue
		}
		identity := pathLstat(path)
		if identity.Kind != "directory" {
			return BaselineReceipt{}, fmt.Errorf("baseline package path %s is no longer a real directory: %s", name, path)
		}
		identity.Digest = digest
		receipt.PathIdentities[name] = identity
	}
	if err := validateCanonicalNamespaceRelations(receipt.CanonicalPaths, "baseline"); err != nil {
		return BaselineReceipt{}, err
	}

	return receipt, nil
}

// validateCanonicalNamespaceRelations checks the relationships that make a
// receipt meaningful, rather than reporting PASS for independently canonical
// paths that still identify the same namespace. A project root is expected to
// contain its state, resources, hook files, and installed runtime; the runtime
// sibling is expected to contain that runtime. All other namespace identities
// must be disjoint, and sourceRoot is never allowed to overlap a destination.
func validateCanonicalNamespaceRelations(paths map[string]string, label string) error {
	names := make([]string, 0, len(paths))
	for name, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if !filepath.IsAbs(path) || filepath.Clean(path) != vcs.CanonicalPath(path) {
			return fmt.Errorf("%s canonical path %s is not a canonical absolute path: %s", label, name, path)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for leftIndex := 0; leftIndex < len(names); leftIndex++ {
		left := names[leftIndex]
		for rightIndex := leftIndex + 1; rightIndex < len(names); rightIndex++ {
			right := names[rightIndex]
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
	if left == "runtimeSibling" && (right == "projectRoot" || right == "stateRoot" || right == "resourceRoot" || right == "hookConfig" || right == "managedRule" || right == "launcher") ||
		right == "runtimeSibling" && (left == "projectRoot" || left == "stateRoot" || left == "resourceRoot" || left == "hookConfig" || left == "managedRule" || left == "launcher") {
		return true
	}
	return (left == "installedTarget" || left == "target") && right == "runtimeSibling" ||
		(right == "installedTarget" || right == "target") && left == "runtimeSibling"
}

func WriteBaselineReceipt(path string, receipt BaselineReceipt) error {
	if strings.TrimSpace(receipt.VCSIdentity) == "" {
		return fmt.Errorf("baseline VCS identity is required")
	}
	if strings.TrimSpace(receipt.PackageDigest) == "" {
		return fmt.Errorf("baseline package digest is required")
	}
	return writeJSONAtomically(path, receipt)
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

// PackageReceipt computes a deterministic digest over package files.  Symlink
// entries are rejected instead of followed, which makes a receipt immutable
// with respect to a mutable development worktree.
func PackageReceipt(root string, disjointFrom ...string) (PackageReceiptReport, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return PackageReceiptReport{}, err
	}
	root = filepath.Clean(root)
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
	entries := make([]PackageEntry, 0)
	packageManifest, err := loadPackageManifest(root)
	if err != nil && !os.IsNotExist(err) {
		return PackageReceiptReport{}, err
	}
	// In a source checkout, Git already identifies local, untracked data.
	// Tracked and manifest-declared files remain package inputs even when an
	// ignore rule matches them.
	ignored := map[string]bool{}
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		out, err := exec.Command("git", "-C", root, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z").Output()
		if err != nil {
			return PackageReceiptReport{}, fmt.Errorf("resolve local package exclusions: %w", err)
		}
		for _, name := range strings.Split(string(out), "\x00") {
			if name != "" {
				ignored[strings.TrimSuffix(name, "/")] = true
			}
		}
	}
	err = filepath.WalkDir(root, func(path string, dirEntry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		ignoredPath := false
		for name := range ignored {
			if filepath.ToSlash(rel) == name || strings.HasPrefix(filepath.ToSlash(rel), name+"/") {
				ignoredPath = true
				break
			}
		}
		// Local development executors/evidence are not immutable package inputs.
		if excludedPackagePath(rel, dirEntry.IsDir()) || ignoredPath && !manifestContainsPath(packageManifest.Parts, filepath.ToSlash(rel), dirEntry.IsDir()) {
			if dirEntry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if dirEntry.IsDir() {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("package entry %s is a symlink; immutable packages must contain copies", filepath.ToSlash(rel))
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("package entry %s is not a regular file", filepath.ToSlash(rel))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		realPath := filepath.Join(rootReal, rel)
		sum := sha256.Sum256(data)
		entries = append(entries, PackageEntry{Path: filepath.ToSlash(rel), Mode: uint32(info.Mode().Perm()), Size: info.Size(), SHA256: hex.EncodeToString(sum[:]), RealPath: filepath.Clean(realPath)})
		return nil
	})
	if err != nil {
		return PackageReceiptReport{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	digest := packageEntriesDigest(entries)
	receipt := PackageReceiptReport{Root: root, Digest: digest, Entries: entries}
	if err := receipt.checkDisjoint(rootReal, disjointFrom); err != nil {
		return PackageReceiptReport{}, err
	}
	return receipt, nil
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

type RegistryRecord = registry.RegistryRecord

type RegistryDocument struct {
	SchemaVersion int              `json:"schemaVersion"`
	Epoch         uint64           `json:"epoch"`
	Records       []RegistryRecord `json:"records"`
}

type AdmissionReceipt struct {
	Code           string            `json:"code"`
	Accepted       bool              `json:"accepted"`
	Status         string            `json:"status,omitempty"`
	RecordID       string            `json:"recordId,omitempty"`
	Registry       string            `json:"registry,omitempty"`
	Target         string            `json:"target,omitempty"`
	Scope          string            `json:"scope,omitempty"`
	Host           string            `json:"host,omitempty"`
	CanonicalPaths map[string]string `json:"canonicalPaths,omitempty"`
	Reason         string            `json:"reason,omitempty"`
	CreatedAt      string            `json:"createdAt"`
}

func LoadRegistry(path string) (RegistryDocument, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return RegistryDocument{}, err
	}
	var doc RegistryDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return RegistryDocument{}, fmt.Errorf("registry JSON is invalid: %w", err)
	}
	if doc.SchemaVersion != RegistrySchemaVersion {
		return RegistryDocument{}, fmt.Errorf("registry schema version %d is unsupported", doc.SchemaVersion)
	}
	return doc, nil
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

func AdmitRegistry(path, recordID string) (AdmissionReceipt, error) {
	path = filepath.Clean(path)
	unlock, err := acquireRegistryLock(path)
	if err != nil {
		return AdmissionReceipt{Registry: path, RecordID: recordID, Code: "UNREGISTERED_INSTALL", Reason: err.Error(), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}, err
	}
	defer unlock()
	return admitRegistryUnlocked(path, recordID)
}

func admitRegistryUnlocked(path, recordID string) (AdmissionReceipt, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	receipt := AdmissionReceipt{Registry: filepath.Clean(path), RecordID: recordID, CreatedAt: now}
	doc, err := LoadRegistry(path)
	if err != nil {
		receipt.Code, receipt.Reason = "UNREGISTERED_INSTALL", err.Error()
		return receipt, writeAdmissionReceipt(path, receipt)
	}
	return admitRegistryDoc(path, recordID, doc, receipt)
}

// admitRegistryDoc validates records and installed identity from the caller's
// loaded registry document, writing a rejection receipt on admission failure.
func admitRegistryDoc(path, recordID string, doc RegistryDocument, receipt AdmissionReceipt) (AdmissionReceipt, error) {
	for _, record := range doc.Records {
		if record.ID != recordID {
			continue
		}
		receipt.Target = record.Target
		receipt.Scope = record.Scope
		receipt.Host = record.Host
		receipt.CanonicalPaths = record.CanonicalPaths
		if strings.EqualFold(record.Status, "active") && validAdmissionRegistryRecord(record) {
			if identityErr := verifyRegisteredTargetIdentity(record); identityErr != nil {
				receipt.Code = "UNREGISTERED_INSTALL"
				receipt.Reason = identityErr.Error()
				return receipt, writeAdmissionReceipt(path, receipt)
			}
			receipt.Code, receipt.Accepted = "ADMITTED", true
			return receipt, nil
		}
		receipt.Code = "UNREGISTERED_INSTALL"
		if !strings.EqualFold(record.Status, "active") {
			receipt.Reason = "registry record is disabled"
		} else {
			receipt.Reason = "registry record is incomplete; target, scope, host, project/state/resource roots and canonical paths are required"
		}
		return receipt, writeAdmissionReceipt(path, receipt)
	}
	receipt.Code, receipt.Reason = "UNREGISTERED_INSTALL", "registry record is missing"
	return receipt, writeAdmissionReceipt(path, receipt)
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
	if record.CanonicalPaths == nil {
		record.CanonicalPaths = map[string]string{}
	}
	for key, value := range record.CanonicalPaths {
		if strings.TrimSpace(value) != "" {
			record.CanonicalPaths[key] = vcs.CanonicalPath(value)
		}
	}
}

func validRegistryRecord(record RegistryRecord) bool {
	if record.HookLauncherPath != "" && (record.HookConfig == "" || !filepath.IsAbs(record.HookLauncherPath)) {
		return false
	}
	for _, value := range []string{record.ID, record.Scope, record.Host} {
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	for _, path := range []string{record.Target, record.LauncherPath, record.ProjectRoot, record.StateRoot, record.ResourceRoot, record.RuntimeSibling} {
		if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
			return false
		}
	}
	if record.Scope != "global" && record.Scope != "project" {
		return false
	}
	// Canonical paths are the bridge's proof that the registered roots are the
	// roots the candidate will actually use.  Target and launcher are mandatory
	// bindings; accepting a record that only names a project would let a
	// different installed package write the same registry.
	fields := map[string]string{"target": record.Target, "launcher": record.LauncherPath, "projectRoot": record.ProjectRoot, "stateRoot": record.StateRoot, "resourceRoot": record.ResourceRoot, "runtimeSibling": record.RuntimeSibling, "hookConfig": record.HookConfig, "releaseRoot": record.ReleaseRoot}
	for key, field := range fields {
		value, ok := record.CanonicalPaths[key]
		if (key == "hookConfig" || key == "releaseRoot") && strings.TrimSpace(field) == "" {
			continue
		}
		if !ok || strings.TrimSpace(value) == "" || !filepath.IsAbs(value) || filepath.Clean(value) != vcs.CanonicalPath(field) {
			return false
		}
	}
	for key, value := range record.CanonicalPaths {
		if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) {
			return false
		}
		if _, known := fields[key]; !known {
			return false
		}
	}
	return validateCanonicalNamespaceRelations(record.CanonicalPaths, "registry record") == nil
}

func writeAdmissionReceipt(registryPath string, receipt AdmissionReceipt) error {
	return writeJSONAtomically(registryPath+".admission.json", receipt)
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
