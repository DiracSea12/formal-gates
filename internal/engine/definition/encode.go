package definition

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// The canonical artifact declares the current engine writer and public surface.
const (
	artifactSchema = "https://formal-gates.dev/schema/workflow-definition-v2.json"
	artifactID     = "formal-gates.workflow"
	// StateSchemaVersion binds persisted data and its event, receipt and recovery
	// interpretation. Incompatible interpretation requires a different version.
	StateSchemaVersion       = "10"
	artifactWriter           = "engine"
	artifactTransactionOwner = "engine"
)

// artifactEntrypoints 是制品信封的公共入口声明（沿冻结值）。
var artifactEntrypoints = []string{"workflow start", "workflow drive", "workflow submit", "workflow show", "workflow status", "workflow next", "workflow diagnose", "workflow guard-preview"}

// definitionWire 是制品顶层 wire 结构。字段声明序即 JSON 键序（encoding/json
// 对 struct 字段按声明序输出）；信封字段在前，拓扑字段（entryNode/steps）在后。
type definitionWire struct {
	Schema             string     `json:"$schema"`
	ID                 string     `json:"id"`
	Version            string     `json:"version"`
	StateSchemaVersion string     `json:"stateSchemaVersion"`
	Writer             string     `json:"writer"`
	TransactionOwner   string     `json:"transactionOwner"`
	Entrypoints        []string   `json:"entrypoints"`
	EntryNode          string     `json:"entryNode"`
	Steps              []stepWire `json:"steps"`
}

// stepWire 是单步 wire 结构：公共头（含 compiler 派生的 ordinal 与物化的
// authority/runner）+ 可选共享 IO 段 + 变体 payload。零值归一化：可选策略
// 指针化（retry）、空集合省略（dependencies/preconditions/postconditions/
// io）、默认枚举位省略（negated）。Payload 用 RawMessage 承载：encode 侧由
// payload wire 结构内层编码（同一 HTML 转义策略），decode 侧按 kind 严格解析。
type stepWire struct {
	ID                string          `json:"id"`
	NodeID            string          `json:"nodeId"`
	Ordinal           int             `json:"ordinal"`
	Kind              string          `json:"kind"`
	DefinitionVersion string          `json:"definitionVersion"`
	Dependencies      []string        `json:"dependencies,omitempty"`
	Authority         string          `json:"authority"`
	Runner            string          `json:"runner"`
	IO                *ioWire         `json:"io,omitempty"`
	Payload           json.RawMessage `json:"payload"`
}

// ioWire 是三个可执行变体的共享 IO 段。
type ioWire struct {
	InputCodec     string          `json:"inputCodec"`
	OutputCodec    string          `json:"outputCodec"`
	Preconditions  []predicateWire `json:"preconditions,omitempty"`
	Postconditions []predicateWire `json:"postconditions,omitempty"`
}

type predicateWire struct {
	ID      string `json:"id"`
	Negated bool   `json:"negated,omitempty"`
}

// 变体 payload wire 与 IR payload 一一对应；duration 使用 int64 纳秒。
// local 的 timeout、retry 可选。
type localPayloadWire struct {
	Handler   string     `json:"handler"`
	TimeoutNs int64      `json:"timeoutNs,omitempty"`
	Retry     *retryWire `json:"retry,omitempty"`
}

type hostPayloadWire struct {
	Handler   string `json:"handler"`
	Boundary  string `json:"boundary"`
	Operation string `json:"operation"`
	Schema    string `json:"schema"`
	TimeoutNs int64  `json:"timeoutNs"`
}

type agentPayloadWire struct {
	Handler      string `json:"handler"`
	Reason       string `json:"nonProgrammableReason"`
	ReviewSeries string `json:"reviewSeries,omitempty"`
	TimeoutNs    int64  `json:"timeoutNs"`
}

type retryWire struct {
	MaxAttempts int   `json:"maxAttempts"`
	BackoffNs   int64 `json:"backoffNs,omitempty"`
}

// kindProfiles binds each wire kind to its compiled payload type.
var kindProfiles = map[StepKind]reflect.Type{
	KindLocal:      reflect.TypeFor[CompiledLocalStep](),
	KindHostAction: reflect.TypeFor[CompiledHostActionStep](),
	KindAgent:      reflect.TypeFor[CompiledAgentStep](),
}

// authoredKind supplies the variant's derived execution identity when loading.
func authoredKind(kind StepKind) Step {
	switch kind {
	case KindLocal:
		return LocalStep{}
	case KindHostAction:
		return HostActionStep{}
	case KindAgent:
		return AgentStep{}
	}
	return nil
}

// Encode serializes compiler output using the canonical wire structures. Durations
// are integer nanoseconds. Diagnostic markers and mismatched variants are rejected.
func Encode(cd *CompiledDefinition) ([]byte, error) {
	if err := checkCoherence(cd); err != nil {
		return nil, err
	}
	w, err := definitionToWire(cd)
	if err != nil {
		return nil, err
	}
	return CanonicalJSON(w)
}

// CanonicalJSON encodes engine artifacts with two-space indentation and one trailing newline.
func CanonicalJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return nil, fmt.Errorf("encoder: %w", err)
	}
	// json.Encoder.Encode 自带恰一个尾随换行，即 canonical 空白形态。
	return buf.Bytes(), nil
}

// Decode 把 canonical 制品字节解析回 CompiledDefinition。两级严格
// （外层与 payload 各自 DisallowUnknownFields，closed world 不被未知字段
// 穿透）；信封字段与常量精确比对（防 decode→encode 静默"归一化"改写身份）；
// kind/payload/authority/runner 与结构一致性在加载时复核。
func Decode(data []byte) (*CompiledDefinition, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var w definitionWire
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("encoder: decode definition: %w", err)
	}
	// 制品是单一 JSON 文档；尾随内容（常见操作失误）不得被静默丢弃。
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, errors.New("encoder: decode definition: trailing content after JSON document")
	}
	if err := checkEnvelope(&w); err != nil {
		return nil, err
	}
	cd := &CompiledDefinition{Version: DefinitionVersion(w.Version), EntryNode: NodeID(w.EntryNode)}
	cd.Steps = make([]CompiledStep, 0, len(w.Steps))
	for i := range w.Steps {
		cs, err := stepFromWire(&w.Steps[i])
		if err != nil {
			return nil, err
		}
		cd.Steps = append(cd.Steps, *cs)
	}
	if err := checkLoadedCoherence(cd); err != nil {
		return nil, err
	}
	return cd, nil
}

// Digest 返回制品字节的 SHA-256 摘要（sha256: 前缀，与仓库现行格式一致）。
// DefinitionDigest 即本函数对 canonical 制品字节的结果。
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// DirectoryName names the directory of one identity. The name is short because
// projects and the programs run on them build paths inside the directory.
func DirectoryName(identity ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(identity, "\x00")))
	return hex.EncodeToString(sum[:6])
}

// checkEnvelope 校验制品信封与常量精确一致：信封身份字段（$schema/id/
// stateSchemaVersion/writer/transactionOwner/entrypoints）是 canonical 形态
// 的一部分，不得由解码方静默改写。
func checkEnvelope(w *definitionWire) error {
	checks := []struct {
		field, observed, expected string
	}{
		{"$schema", w.Schema, artifactSchema},
		{"id", w.ID, artifactID},
		{"stateSchemaVersion", w.StateSchemaVersion, StateSchemaVersion},
		{"writer", w.Writer, artifactWriter},
		{"transactionOwner", w.TransactionOwner, artifactTransactionOwner},
	}
	for _, c := range checks {
		if c.observed != c.expected {
			return fmt.Errorf("encoder: envelope %s = %q, want %q", c.field, c.observed, c.expected)
		}
	}
	if len(w.Entrypoints) != len(artifactEntrypoints) {
		return fmt.Errorf("encoder: envelope entrypoints = %v, want %v", w.Entrypoints, artifactEntrypoints)
	}
	for i, ep := range artifactEntrypoints {
		if w.Entrypoints[i] != ep {
			return fmt.Errorf("encoder: envelope entrypoints = %v, want %v", w.Entrypoints, artifactEntrypoints)
		}
	}
	if w.Version == "" || w.EntryNode == "" || len(w.Steps) == 0 {
		return fmt.Errorf("encoder: envelope requires version, entryNode and steps")
	}
	return nil
}

// checkCoherence accepts compiler output and enforces the encoding variant boundary.
func checkCoherence(cd *CompiledDefinition) error {
	if cd == nil {
		return errors.New("encoder: nil definition")
	}
	if cd.MissingEngineAdapter {
		return errors.New("encoder: definition carries MISSING_ENGINE_ADAPTER marker; diagnostic-only definitions must not become the canonical artifact")
	}
	for _, cs := range cd.Steps {
		profile, ok := kindProfiles[cs.Header.Kind]
		if !ok {
			return fmt.Errorf("encoder: step %q: unknown kind %q", cs.Header.ID, cs.Header.Kind)
		}
		if reflect.TypeOf(cs.Payload) != profile {
			return fmt.Errorf("encoder: step %q: payload %s does not match kind %s", cs.Header.ID, payloadTypeName(cs.Payload), cs.Header.Kind)
		}
	}
	return nil
}

// checkLoadedCoherence validates persisted structure before admitting a definition.
func checkLoadedCoherence(cd *CompiledDefinition) error {
	if err := checkCoherence(cd); err != nil {
		return err
	}
	if cd.Version == "" || cd.EntryNode == "" || len(cd.Steps) == 0 {
		return errors.New("encoder: definition requires version, entryNode and steps")
	}
	index := make(map[StepID]bool, len(cd.Steps))
	for i := range cd.Steps {
		index[cd.Steps[i].Header.ID] = true
	}
	seenIDs := make(map[StepID]bool, len(cd.Steps))
	seenOrdinals := make(map[int]StepID, len(cd.Steps))
	for i := range cd.Steps {
		cs := &cd.Steps[i]
		if seenIDs[cs.Header.ID] {
			return fmt.Errorf("encoder: duplicate step id %q", cs.Header.ID)
		}
		seenIDs[cs.Header.ID] = true
		if prev, dup := seenOrdinals[cs.Header.Ordinal]; dup {
			return fmt.Errorf("encoder: steps %q and %q share ordinal %d", prev, cs.Header.ID, cs.Header.Ordinal)
		}
		seenOrdinals[cs.Header.Ordinal] = cs.Header.ID
		for _, d := range cs.Header.Dependencies {
			if !index[d] {
				return fmt.Errorf("encoder: step %q: dependency %q not found", cs.Header.ID, d)
			}
		}
		variant := authoredKind(cs.Header.Kind)
		if cs.Header.Authority != variant.authority() || cs.Header.Runner != variant.runnerKind() {
			return fmt.Errorf("encoder: step %q: authority/runner = %s/%s, want %s/%s for kind %s",
				cs.Header.ID, cs.Header.Authority, cs.Header.Runner, variant.authority(), variant.runnerKind(), cs.Header.Kind)
		}
		if cs.Header.DefinitionVersion != cd.Version {
			return fmt.Errorf("encoder: step %q: definitionVersion %q != definition %q", cs.Header.ID, cs.Header.DefinitionVersion, cd.Version)
		}
	}
	return nil
}

func payloadTypeName(p payload) string {
	return diagnosticTypeName(p, "compiler")
}

// diagnosticTypeName preserves the authored and compiled type names in diagnostics.
func diagnosticTypeName(value any, component string) string {
	name := fmt.Sprintf("%T", value)
	if local, ok := strings.CutPrefix(name, "definition."); ok {
		return component + "." + local
	}
	if local, ok := strings.CutPrefix(name, "*definition."); ok {
		return "*" + component + "." + local
	}
	return name
}

// definitionToWire 把 IR 转为 wire 结构（变体判别唯一 encode 侧 switch）。
func definitionToWire(cd *CompiledDefinition) (*definitionWire, error) {
	w := &definitionWire{
		Schema:             artifactSchema,
		ID:                 artifactID,
		Version:            string(cd.Version),
		StateSchemaVersion: StateSchemaVersion,
		Writer:             artifactWriter,
		TransactionOwner:   artifactTransactionOwner,
		Entrypoints:        artifactEntrypoints,
		EntryNode:          string(cd.EntryNode),
		Steps:              make([]stepWire, 0, len(cd.Steps)),
	}
	for i := range cd.Steps {
		cs := &cd.Steps[i]
		sw := stepWire{
			ID:                string(cs.Header.ID),
			NodeID:            string(cs.Header.NodeID),
			Ordinal:           cs.Header.Ordinal,
			Kind:              string(cs.Header.Kind),
			DefinitionVersion: string(cs.Header.DefinitionVersion),
			Authority:         string(cs.Header.Authority),
			Runner:            string(cs.Header.Runner),
		}
		if deps := idStrings(cs.Header.Dependencies); len(deps) > 0 {
			sw.Dependencies = deps
		}
		sw.IO = ioToWire(&cs.IO)
		payload, err := payloadToWire(cs)
		if err != nil {
			return nil, err
		}
		raw, err := marshalPayload(payload)
		if err != nil {
			return nil, err
		}
		sw.Payload = raw
		w.Steps = append(w.Steps, sw)
	}
	return w, nil
}

func ioToWire(io *IO) *ioWire {
	out := &ioWire{InputCodec: string(io.InputCodec), OutputCodec: string(io.OutputCodec)}
	if len(io.Preconditions) > 0 {
		out.Preconditions = predicateWires(io.Preconditions)
	}
	if len(io.Postconditions) > 0 {
		out.Postconditions = predicateWires(io.Postconditions)
	}
	return out
}

func predicateWires(refs []PredicateRef) []predicateWire {
	out := make([]predicateWire, 0, len(refs))
	for _, ref := range refs {
		out = append(out, predicateWire{ID: string(ref.ID), Negated: ref.Negated})
	}
	return out
}

func retryToWire(r *RetryPolicy) *retryWire {
	if r == nil {
		return nil
	}
	return &retryWire{MaxAttempts: r.MaxAttempts, BackoffNs: int64(r.Backoff)}
}

func idStrings(ids []StepID) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, string(id))
	}
	return out
}

// payloadToWire 是 encode 侧唯一变体感知点：IR payload 类型 -> payload wire。
func payloadToWire(cs *CompiledStep) (any, error) {
	switch p := cs.Payload.(type) {
	case CompiledLocalStep:
		return localPayloadWire{Handler: string(p.Handler), TimeoutNs: int64(p.Timeout), Retry: retryToWire(p.Retry)}, nil
	case CompiledHostActionStep:
		return hostPayloadWire{Handler: string(p.Handler), Boundary: string(p.Boundary),
			Operation: string(p.Operation), Schema: string(p.Schema), TimeoutNs: int64(p.Timeout)}, nil
	case CompiledAgentStep:
		return agentPayloadWire{Handler: string(p.Handler), Reason: string(p.Reason), ReviewSeries: string(p.ReviewSeries),
			TimeoutNs: int64(p.Timeout)}, nil
	default:
		return nil, fmt.Errorf("encoder: step %q: unknown payload variant %s", cs.Header.ID, payloadTypeName(cs.Payload))
	}
}

// marshalPayload 把 payload wire 内层编码为 RawMessage。内层同样关闭 HTML
// 转义，与外层 canonical 形态一致；Encoder 自带的尾换行在外层嵌入时被压缩
// 丢弃，不影响制品字节。
func marshalPayload(payload any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, fmt.Errorf("encoder: marshal payload: %w", err)
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}
