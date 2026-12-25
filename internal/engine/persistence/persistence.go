// Package persistence 是 engine 的持久化基座。
//
// 本包在调用方给定的状态目录内读写。基座能力：
//
//   - 版本信封：state 文档携带 writer/stateSchemaVersion/
//     workflowDefinitionVersion/packageDigest 四字段信封，外加与
//     packageDigest 双重绑定的 definitionDigest。读取侧严格校验：
//     缺失或任一字段不精确匹配一律 UNSUPPORTED_RUN_VERSION 写前拒绝、
//     绝不写状态。
//   - 原子保存：锁内一次版本比较加一次原子替换（internal/atomicfile）。
//     进程中断后磁盘上是旧状态或新状态的完整提交，调用方重放同一事件，
//     不补做写入。
//   - 完整性摘要：contentDigest 对状态内容计算，读取与写入路径都与
//     信封一起校验，篡改可检测。
//   - 文件锁：状态目录级独占写锁，委托 internal/coordination 的内核
//     文件锁（flock/LockFile）：同目录并发写跨进程互斥，持有者崩溃由
//     内核自动释放，遗留锁文件不阻塞后续写入。
//   - revision/CAS：每次写入携带期望 revision，锁内重读不匹配即冲突
//     拒绝。
//   - external fingerprint 重验：替换前在锁内重新收集一次外部事实指纹，
//     已变化则直接拒绝，什么都不写。
//
// 常量同源与依赖方向：
//
//   - workflowDefinitionVersion 与 definitionDigest 直接引用
//     internal/engine/definition 的生成身份常量（identity_gen.go，与
//     definitions/workflow.json 由同一生成动作产出）；
//   - stateSchemaVersion directly uses the unique current encoder constant;
//   - 本包不导入 internal/validate：engine 包不得反向依赖。
package persistence

import (
	"bytes"
	"encoding/json"
	"fmt"

	"formal-gates/internal/engine/definition"
)

const (
	// Writer 是版本信封 writer 字段的唯一合法值：state 只能由 engine 写入。
	Writer = "engine"

	// UnsupportedRunVersionCode 与 internal/validate 的冻结错误码同值
	// （测试钉死）：
	// 版本身份缺失或不精确匹配的统一拒绝码。
	UnsupportedRunVersionCode = "UNSUPPORTED_RUN_VERSION"
	// StateIntegrityCode 是完整性摘要不符（内容被篡改或损坏）的拒绝码。
	StateIntegrityCode = "STATE_INTEGRITY_MISMATCH"
	// RevisionConflictCode 是 CAS 冲突（期望 revision 与锁内现状不符）的拒绝码。
	RevisionConflictCode = "REVISION_CONFLICT"
	// FingerprintChangedCode 是外部事实指纹在写入前已变化的拒绝码。
	FingerprintChangedCode = "FINGERPRINT_CHANGED"
)

// Envelope 是 state 文档的版本信封。四个身份字段之外，definitionDigest
// 与 packageDigest 是双重绑定字段：definitionDigest 绑定拓扑与语义身份
// （同源 definition 生成常量），packageDigest 绑定创建 run 的实现字节
// （由安装事务计算并注入）。当前写权限由 Store 的 Admission 窗口独立验证。
type Envelope = definition.RunEnvelope

// expectedEnvelope 返回当前 engine 身份下的唯一合法信封。
func expectedEnvelope(cfg Config) Envelope {
	if cfg.Envelope != nil {
		return *cfg.Envelope
	}
	return Envelope{
		Writer:                    Writer,
		StateSchemaVersion:        definition.StateSchemaVersion,
		WorkflowDefinitionVersion: definition.WorkflowDefinitionVersion,
		DefinitionSource:          cfg.DefinitionSource,
		DefinitionDigest:          definition.WorkflowDefinitionDigest,
		PackageDigest:             cfg.PackageDigest,
		InstalledTargetIdentity:   cfg.InstalledTargetIdentity,
	}
}

// validateEnvelope 逐字段精确比对信封。缺失字段即零值，同样落入不精确
// 匹配；调用方据此在写入前拒绝，本包不做迁移、修复或兼容读取。
func validateEnvelope(observed Envelope, cfg Config) error {
	expected := expectedEnvelope(cfg)
	return ValidateEnvelopeAgainst(observed, expected)
}

// ValidateEnvelopeAgainst checks provenance against the adopted original
// envelope. Interpretation belongs to its reader and runtime capability check.
func ValidateEnvelopeAgainst(observed, expected Envelope) error {
	checks := []struct {
		field, got, want string
	}{
		{"writer", observed.Writer, expected.Writer},
		{"stateSchemaVersion", observed.StateSchemaVersion, expected.StateSchemaVersion},
		{"workflowDefinitionVersion", observed.WorkflowDefinitionVersion, expected.WorkflowDefinitionVersion},
		{"definitionDigest", observed.DefinitionDigest, expected.DefinitionDigest},
		{"packageDigest", observed.PackageDigest, expected.PackageDigest},
	}
	if expected.DefinitionSource != "" {
		checks = append(checks, struct{ field, got, want string }{"definitionSource", observed.DefinitionSource, expected.DefinitionSource})
	}
	if expected.InstalledTargetIdentity != "" {
		checks = append(checks, struct{ field, got, want string }{"installedTargetIdentity", observed.InstalledTargetIdentity, expected.InstalledTargetIdentity})
	}
	for _, check := range checks {
		if check.got != check.want {
			return &UnsupportedRunVersionError{Field: check.field, Expected: check.want, Observed: check.got}
		}
	}
	return nil
}

// UnsupportedRunVersionError 表示 state 版本身份缺失或不精确匹配
// 。携带该错误的读取/写入路径绝不写状态。
type UnsupportedRunVersionError struct {
	Field    string
	Expected string
	Observed string
}

func (e *UnsupportedRunVersionError) Error() string {
	return fmt.Sprintf("%s: %s expected %q, got %q", UnsupportedRunVersionCode, e.Field, e.Expected, e.Observed)
}

// IntegrityMismatchError 表示 contentDigest 与实际内容不符：状态文件被
// 篡改或损坏。携带该错误的路径绝不写状态。
type IntegrityMismatchError struct {
	Path     string
	Expected string
	Observed string
}

func (e *IntegrityMismatchError) Error() string {
	return fmt.Sprintf("%s: %s content digest expected %q, got %q", StateIntegrityCode, e.Path, e.Expected, e.Observed)
}

// RevisionConflictError 表示期望 revision 与锁内重读到的实际 revision
// 不一致（CAS 失败）：期间已有其他写入推进，本次写入拒绝。
type RevisionConflictError struct {
	Path     string
	Expected uint64
	Observed uint64
}

func (e *RevisionConflictError) Error() string {
	return fmt.Sprintf("%s: %s revision expected %d, got %d", RevisionConflictCode, e.Path, e.Expected, e.Observed)
}

// FingerprintChangedError 表示外部事实在写入前已不同于调用方据以决策的指纹。
type FingerprintChangedError struct {
	Expected string
	Observed string
}

func (e *FingerprintChangedError) Error() string {
	return fmt.Sprintf("%s: expected %q, got %q; nothing written", FingerprintChangedCode, e.Expected, e.Observed)
}

// LockHeldError 表示状态目录写锁被其他持有者占用（同目录并发写互斥）。
type LockHeldError struct {
	Path string
}

func (e *LockHeldError) Error() string {
	return fmt.Sprintf("LOCK_HELD: state directory write lock is held: %s", e.Path)
}

// document 是 state 文件的完整 wire 形态：信封字段 + 单调 revision +
// 完整性摘要 + 内容。Content 以 RawMessage 原样承载调用方内容，本包
// 不理解其内部结构。
type document struct {
	Envelope
	Revision      uint64          `json:"revision"`
	ContentDigest string          `json:"contentDigest"`
	Content       json.RawMessage `json:"content"`
}

// contentDigestOf 计算 content 紧凑 JSON 字节的完整性摘要（复用 encoder
// 的 sha256: 前缀格式）。摘要两侧都取紧凑形态（Save 侧 json.Marshal、
// Load 侧 json.Compact）：外层文档以缩进形态书写时内嵌内容会被重新
// 缩进，摘要不因展示形态漂移，而内容的任何语义变化都会改变摘要。
func contentDigestOf(compactContent []byte) string {
	return definition.Digest(compactContent)
}

// compactContent 把 content 归一为紧凑 JSON 字节。
func compactContent(raw json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, fmt.Errorf("persistence: compact content: %w", err)
	}
	return buf.Bytes(), nil
}
