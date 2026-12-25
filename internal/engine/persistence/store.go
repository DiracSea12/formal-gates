package persistence

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
)

// 状态目录内的协议文件名。
const (
	stateFileName = "state.json"
	lockFileName  = "write.lock"
)

// Config 是 Store 的身份配置。本包只做信封校验，安装身份摘要的实际计算
// 与安装绑定由安装事务交付，这里由调用方注入期望值并参与逐字段精确校验。
type Config struct {
	RetainedEntries []string
	RemovedEntries  []string
	// Envelope is a run's complete identity. Without it, the identity is the
	// current engine's envelope for PackageDigest, the owning runtime's
	// installation digest, and the optional definition file and installed
	// target that bind a candidate run.
	Envelope                *Envelope
	PackageDigest           string
	DefinitionSource        string
	InstalledTargetIdentity string
	// AcquireAdmission admits the owning installation before any Store lock.
	// Its release keeps that admission valid through the actual write window.
	// Standalone persistence/protocol callers can omit installation integration;
	// a candidate facade always supplies its immutable run binding.
	AcquireAdmission func() (func(), error)
}

// Snapshot 是一次成功 Load 的只读结果：revision、内容摘要与内容字节。
// 信封字段已经严格校验等于当前 engine 身份，不再单独暴露。
type Snapshot struct {
	Revision      uint64
	ContentDigest string
	Content       json.RawMessage
}

// Transaction 是一次写事务的输入：读 state → Observe → Decide 之后，调用方带着读到的 revision
// 与观察到的外部事实指纹进入 Save。
type Transaction struct {
	// ExpectedRevision 是调用方读 state 时看到的 revision；Save 在锁内
	// 重读后不匹配即 CAS 冲突拒绝。
	ExpectedRevision uint64
	// ExpectedFingerprint 是调用方 Observe 得到的外部事实指纹（例如
	// decision.Observation.Digest 的结果）；空值拒绝。
	ExpectedFingerprint string
	// CollectFingerprint 在锁内替换状态文件之前调用，必须重新收集外部事实
	// 而不是返回缓存值。
	CollectFingerprint func() (string, error)
	// Content 是新状态内容；nil 拒绝。内容结构对本包不透明。
	Content any
}

// SaveResult 是提交完结后的最小结果。
type SaveResult struct {
	Revision uint64
}

// Store 管理一个隔离状态目录的 engine state 读取与写入。
type Store struct {
	dir string
	cfg Config
	// verified 记住最近一次通过信封与摘要校验的文件字节及其解析结果。
	// 每次读取都从磁盘重读 state.json；只有读到逐字节相同的内容时才复用
	// 这次纯计算的结果，任何写入（含其他进程）都会改变字节而重新校验。
	verified verifiedDocument
}

type verifiedDocument struct {
	mu   sync.Mutex
	data []byte
	doc  document
}

// lookup 返回与 data 逐字节相同的已校验文档副本。
func (v *verifiedDocument) lookup(data []byte) (*document, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.data == nil || !bytes.Equal(v.data, data) {
		return nil, false
	}
	doc := v.doc
	doc.Content = bytes.Clone(v.doc.Content)
	return &doc, true
}

func (v *verifiedDocument) remember(data []byte, doc *document) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.data = data
	v.doc = *doc
	v.doc.Content = bytes.Clone(doc.Content)
}

// Envelope returns the store's exact version binding for durable evidence.
func (s *Store) Envelope() Envelope { return expectedEnvelope(s.cfg) }

func (s *Store) acquireAdmission() (func(), error) {
	if s.cfg.AcquireAdmission == nil {
		return func() {}, nil
	}
	return s.cfg.AcquireAdmission()
}

// NewStore 构造状态目录的 Store。安装身份摘要必填：没有安装身份就
// 不存在合法信封，任何读写都会被信封校验拒绝，与其在每次操作晚失败，
// 不如在构造期直接拒绝。
func NewStore(dir string, cfg Config) (*Store, error) {
	if strings.TrimSpace(expectedEnvelope(cfg).PackageDigest) == "" {
		return nil, fmt.Errorf("persistence: config PackageDigest is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Store{dir: abs, cfg: cfg}, nil
}

func (s *Store) statePath() string          { return StatePath(s.dir) }
func (s *Store) cleanupIntentPath() string  { return filepath.Join(s.dir, "cleanup.intent.json") }
func (s *Store) cleanupReceiptPath() string { return filepath.Join(s.dir, "cleanup.receipt.json") }
func (s *Store) lockPath() string           { return filepath.Join(s.dir, lockFileName) }

// StatePath names the one file whose replacement commits a run state in dir.
func StatePath(dir string) string { return filepath.Join(dir, stateFileName) }

func writeCleanupEvidence(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

// CleanupTerminal removes the active projection and any staging file an
// interrupted publication left behind after a run has reached its immutable terminal summary. The
// run directory itself, including request.json and terminal-summary.json, is
// intentionally retained for read-only replay. Cleanup takes the same process
// and filesystem locks as Save so a concurrent writer cannot be mistaken for
// a stale protocol file.
func (s *Store) CleanupTerminal() error {
	if s == nil {
		return fmt.Errorf("persistence: cleanup: nil store")
	}
	if complete, err := s.terminalCleanupComplete(); err != nil || complete {
		return err
	}
	unlock, err := s.acquireWrite()
	if err != nil {
		return err
	}
	defer unlock()

	if err := writeCleanupEvidence(s.cleanupIntentPath(), map[string]any{"status": "requested"}); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if slices.Contains(s.cfg.RemovedEntries, name) {
			if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
				return err
			}
			continue
		}
		if name != stateFileName && !atomicfile.IsStagedName(name) {
			continue
		}
		if removeErr := os.Remove(filepath.Join(s.dir, name)); removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
	}
	residue := []string{}
	entries, err = os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if s.retainedTerminalEntry(name) || name == filepath.Base(s.cleanupIntentPath()) {
			continue
		}
		residue = append(residue, name)
	}
	if err := writeCleanupEvidence(s.cleanupReceiptPath(), map[string]any{"status": "reconciled", "residue": len(residue) != 0, "entries": residue}); err != nil {
		return err
	}
	if len(residue) != 0 {
		return fmt.Errorf("persistence: cleanup: residue remains: %s", strings.Join(residue, ", "))
	}
	return os.Remove(s.cleanupIntentPath())
}

// terminalCleanupComplete observes the immutable receipt and actual directory;
// a repeated cleanup with nothing left to remove does not refresh evidence.
func (s *Store) terminalCleanupComplete() (bool, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !s.retainedTerminalEntry(name) {
			return false, nil
		}
	}
	data, err := os.ReadFile(s.cleanupReceiptPath())
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var receipt struct {
		Status  string   `json:"status"`
		Residue bool     `json:"residue"`
		Entries []string `json:"entries"`
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return false, err
	}
	return receipt.Status == "reconciled" && !receipt.Residue && len(receipt.Entries) == 0, nil
}

// retainedTerminalEntry is the finite immutable evidence and lock inventory.
// Cleanup and its recovered completion check use the same inventory.
func (s *Store) retainedTerminalEntry(name string) bool {
	return slices.Contains(s.cfg.RetainedEntries, name) || name == filepath.Base(s.cleanupReceiptPath()) || name == lockFileName
}

// Load 读取并校验当前 state。文件不存在时返回包装的 fs.ErrNotExist；
// 信封缺失或不精确匹配返回 UnsupportedRunVersionError，摘要不符返回
// IntegrityMismatchError。Load 不进入写事务：读到的永远是某一次完整提交，
// 不存在由 ObserveState 确认。
func (s *Store) Load() (*Snapshot, error) {
	doc, err := s.readDocument()
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, fmt.Errorf("persistence: load %s: %w", s.statePath(), os.ErrNotExist)
	}
	return &Snapshot{Revision: doc.Revision, ContentDigest: doc.ContentDigest, Content: doc.Content}, nil
}

// ReadState reads the committed state file of dir outside its write
// transaction.
func ReadState(dir string) ([]byte, error) {
	var data []byte
	err := ObserveState(dir, func(path string) error {
		var err error
		data, err = atomicfile.ReadFile(path)
		return err
	})
	return data, err
}

// ReadFile reads path outside any write transaction. A directory's state file
// is read through ReadState.
func ReadFile(path string) ([]byte, error) {
	if filepath.Base(path) == stateFileName {
		return ReadState(filepath.Dir(path))
	}
	return atomicfile.ReadFile(path)
}

// readDocument 在写事务外读取最终状态文件并完成校验。
func (s *Store) readDocument() (*document, error) {
	return s.decodeDocument(ReadState(s.dir))
}

// readLockedDocument 由写锁持有者读取最终状态文件：锁内没有进行中的替换。
func (s *Store) readLockedDocument() (*document, error) {
	return s.decodeDocument(atomicfile.ReadFile(s.statePath()))
}

// decodeDocument 完成状态文件的信封与完整性摘要校验；文件不存在返回
// (nil, nil)（全新目录，revision 视为 0）。校验是文件字节与本 Store 身份的
// 纯函数，逐字节相同的内容复用上次的校验结果。
func (s *Store) decodeDocument(data []byte, err error) (*document, error) {
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if doc, ok := s.verified.lookup(data); ok {
		return doc, nil
	}
	doc, err := s.verifyDocument(data)
	if err != nil {
		return nil, err
	}
	s.verified.remember(data, doc)
	return doc, nil
}

// verifyDocument 解析文件字节并校验信封与内容摘要，内容归一为紧凑形态。
func (s *Store) verifyDocument(data []byte) (*document, error) {
	var doc document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("persistence: decode %s: %w", s.statePath(), err)
	}
	if err := validateEnvelope(doc.Envelope, s.cfg); err != nil {
		return nil, err
	}
	compact, err := compactContent(doc.Content)
	if err != nil {
		return nil, err
	}
	if observed := contentDigestOf(compact); observed != doc.ContentDigest {
		return nil, &IntegrityMismatchError{Path: s.statePath(), Expected: doc.ContentDigest, Observed: observed}
	}
	doc.Content = compact
	return &doc, nil
}

// Save commits one state: under the directory lock it checks the stored
// envelope, digest and revision, re-reads the external facts, and replaces the
// state file atomically. A process lost before the replacement leaves the
// previous state, one lost after it leaves the new state; the caller replays
// its event against whichever it finds.
func (s *Store) Save(tx Transaction) (SaveResult, error) {
	if tx.Content == nil {
		return SaveResult{}, fmt.Errorf("persistence: save: content is required")
	}
	if tx.CollectFingerprint == nil {
		return SaveResult{}, fmt.Errorf("persistence: save: CollectFingerprint is required")
	}
	if strings.TrimSpace(tx.ExpectedFingerprint) == "" {
		return SaveResult{}, fmt.Errorf("persistence: save: ExpectedFingerprint is required")
	}
	unlock, err := s.acquireWrite()
	if err != nil {
		return SaveResult{}, err
	}
	defer unlock()

	current, err := s.readLockedDocument()
	if err != nil {
		return SaveResult{}, err
	}
	var revision uint64
	if current != nil {
		revision = current.Revision
	}
	if revision != tx.ExpectedRevision {
		return SaveResult{}, &RevisionConflictError{
			Path: s.statePath(), Expected: tx.ExpectedRevision, Observed: revision,
		}
	}
	fingerprint, err := tx.CollectFingerprint()
	if err != nil {
		return SaveResult{}, fmt.Errorf("persistence: save: collect fingerprint: %w", err)
	}
	if fingerprint != tx.ExpectedFingerprint {
		return SaveResult{}, &FingerprintChangedError{Expected: tx.ExpectedFingerprint, Observed: fingerprint}
	}

	content, err := json.Marshal(tx.Content)
	if err != nil {
		return SaveResult{}, fmt.Errorf("persistence: save: encode content: %w", err)
	}
	doc := newDocument(s.cfg, revision+1, contentDigestOf(content), content)
	data, err := definition.CanonicalJSON(doc)
	if err != nil {
		return SaveResult{}, err
	}
	if err := atomicfile.Publish(s.statePath(), data, 0o600, false); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Revision: doc.Revision}, nil
}

// acquireWrite admits the owning installation and takes the process and
// directory locks every change to the state directory holds.
func (s *Store) acquireWrite() (func(), error) {
	admissionRelease, err := s.acquireAdmission()
	if err != nil {
		return nil, err
	}
	processLock := transactionLock(s.dir)
	processLock.Lock()
	unlock, err := s.acquireLock()
	if err != nil {
		processLock.Unlock()
		admissionRelease()
		return nil, err
	}
	return func() {
		unlock()
		processLock.Unlock()
		admissionRelease()
	}, nil
}

// RemoveStaged removes the staging files a lost process left in the state
// directory. Every publication there holds the installation admission, so none
// is in progress under it. Without such a file this takes no lock and writes
// nothing.
func (s *Store) RemoveStaged() error {
	if staged, err := s.stagedFiles(); err != nil || len(staged) == 0 {
		return err
	}
	unlock, err := s.acquireWrite()
	if err != nil {
		return err
	}
	defer unlock()
	staged, err := s.stagedFiles()
	if err != nil {
		return err
	}
	for _, path := range staged {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) stagedFiles() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var staged []string
	for _, entry := range entries {
		if atomicfile.IsStagedName(entry.Name()) {
			staged = append(staged, filepath.Join(s.dir, entry.Name()))
		}
	}
	return staged, nil
}

// newDocument 由当前身份构造带信封的完整文档。
func newDocument(cfg Config, revision uint64, contentDigest string, content []byte) *document {
	env := expectedEnvelope(cfg)
	return &document{
		Envelope:      env,
		Revision:      revision,
		ContentDigest: contentDigest,
		Content:       append(json.RawMessage(nil), content...),
	}
}
