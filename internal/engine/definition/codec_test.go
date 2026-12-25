package definition_test

// 编解码使用 testkit/workflow 的独立三变体协议测试图。

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// compileWorkflow 编译 testkit/workflow 的独立三变体协议测试图。
func compileWorkflow(t *testing.T) *definition.CompiledDefinition {
	t.Helper()
	cd, err := definition.Compile(testWorkflow.Workflow(), testWorkflow.Registry())
	if err != nil {
		t.Fatalf("compile workflow: %v", err)
	}
	return cd
}

func encodeWorkflow(t *testing.T) []byte {
	t.Helper()
	data, err := definition.Encode(compileWorkflow(t))
	if err != nil {
		t.Fatalf("encode workflow: %v", err)
	}
	return data
}

// TestEncodeDeterministic：重复编码同一 IR 产出相同字节（无时间/路径/map
// 遍历序进入输出）。
func TestEncodeDeterministic(t *testing.T) {
	first := encodeWorkflow(t)
	second := encodeWorkflow(t)
	if !bytes.Equal(first, second) {
		t.Error("repeated encoding of the same IR produced different bytes")
	}
	if !bytes.HasSuffix(first, []byte("}\n")) || bytes.Count(first, []byte("\n")) != bytes.Count(bytes.TrimSuffix(first, []byte("\n")), []byte("\n"))+1 {
		t.Error("canonical form must end with exactly one trailing newline")
	}
}

// TestEncodeDecodeRoundTrip：decode→encode 字节不变（ADR-001 验收 3），且
// 解码 IR 与原 IR 深度相等。
func TestEncodeDecodeRoundTrip(t *testing.T) {
	cd := compileWorkflow(t)
	data, err := definition.Encode(cd)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := definition.Decode(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(cd, decoded) {
		t.Error("decoded IR differs from original IR")
	}
	reencoded, err := definition.Encode(decoded)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !bytes.Equal(data, reencoded) {
		t.Errorf("round-trip changed bytes:\n--- original ---\n%s\n--- re-encoded ---\n%s", data, reencoded)
	}
}

// TestDigestFormat：digest 是 sha256: 前缀 + 64 位十六进制（仓库现行格式）。
func TestDigestFormat(t *testing.T) {
	data := encodeWorkflow(t)
	digest := definition.Digest(data)
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		t.Fatalf("digest %q is not sha256-prefixed 64-hex", digest)
	}
	if definition.Digest([]byte("x")) == definition.Digest([]byte("y")) {
		t.Error("digest collided for different inputs")
	}
}

// mutateJSON 把制品按通用 JSON 解析后施加改动再压回紧凑 JSON，用于构造
// 非制品输入（decode 不依赖空白形态，紧凑重排不影响负例语义）。
func mutateJSON(t *testing.T, data []byte, mutate func(doc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestDecodeRejectsUnknownFields：两级严格——外层与 payload 各自
// DisallowUnknownFields，closed world 不被未知字段穿透。
func TestDecodeRejectsUnknownFields(t *testing.T) {
	data := encodeWorkflow(t)

	outer := mutateJSON(t, data, func(doc map[string]any) { doc["surprise"] = true })
	if _, err := definition.Decode(outer); err == nil {
		t.Error("decode accepted an unknown top-level field")
	}

	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	steps := payload["steps"].([]any)
	target := steps[0].(map[string]any)
	payloadObj := target["payload"].(map[string]any)
	payloadObj["surprise"] = 1
	inner, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := definition.Decode(inner); err == nil {
		t.Error("decode accepted an unknown payload field")
	}
}

// TestDecodeRejectsNonCanonicalShapes：尾随内容、缺失 io、null
// payload 等常见操作失误一律拒绝，不得静默"修复"。
func TestDecodeRejectsNonCanonicalShapes(t *testing.T) {
	data := encodeWorkflow(t)
	if _, err := definition.Decode(append(append([]byte{}, data...), []byte("\n{}")...)); err == nil {
		t.Error("decode accepted trailing content")
	}

	// 可执行变体缺 io 键。
	missing := mutateJSON(t, data, func(doc map[string]any) {
		for _, s := range doc["steps"].([]any) {
			step := s.(map[string]any)
			if step["kind"] == "LOCAL" && step["id"] == "entry.parse" {
				delete(step, "io")
			}
		}
	})
	if _, err := definition.Decode(missing); err == nil {
		t.Error("decode accepted a LOCAL step without io")
	}

	// null payload。
	nullPayload := mutateJSON(t, data, func(doc map[string]any) {
		doc["steps"].([]any)[0].(map[string]any)["payload"] = nil
	})
	if _, err := definition.Decode(nullPayload); err == nil {
		t.Error("decode accepted a null payload")
	}
}

// TestDecodeRejectsEnvelopeAndCoherenceTampering：信封身份字段与物化维度
// （kind/authority/definitionVersion）被篡改的制品必须拒绝，decode 不得
// 静默归一化改写身份。
func TestDecodeRejectsEnvelopeAndCoherenceTampering(t *testing.T) {
	data := encodeWorkflow(t)
	cases := []struct {
		name   string
		mutate func(doc map[string]any)
	}{
		{"writer", func(doc map[string]any) { doc["writer"] = "legacy" }},
		{"stateSchemaVersion", func(doc map[string]any) { doc["stateSchemaVersion"] = definition.StateSchemaVersion + "-other" }},
		{"entrypoints", func(doc map[string]any) { doc["entrypoints"] = []any{"workflow start"} }},
		{"schema url", func(doc map[string]any) { doc["$schema"] = "https://elsewhere" }},
		{"step authority", func(doc map[string]any) {
			for _, s := range doc["steps"].([]any) {
				step := s.(map[string]any)
				if step["kind"] == "LOCAL" {
					step["authority"] = "HUMAN"
				}
			}
		}},

		{"step definition version", func(doc map[string]any) {
			doc["steps"].([]any)[0].(map[string]any)["definitionVersion"] = "1"
		}},
		{"empty steps", func(doc map[string]any) { doc["steps"] = []any{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := definition.Decode(mutateJSON(t, data, tc.mutate)); err == nil {
				t.Errorf("decode accepted tampered artifact (%s)", tc.name)
			}
		})
	}
}

// TestDecodeSecondLineRejects 校验重复身份、重复 ordinal 与悬空依赖均被拒绝。
func TestDecodeSecondLineRejects(t *testing.T) {
	data := encodeWorkflow(t)
	cases := []struct {
		name   string
		mutate func(doc map[string]any)
		want   string
	}{

		{"duplicate step id", func(doc map[string]any) {
			steps := doc["steps"].([]any)
			steps[1].(map[string]any)["id"] = steps[0].(map[string]any)["id"]
		}, "duplicate step id"},
		{"duplicate ordinal", func(doc map[string]any) {
			steps := doc["steps"].([]any)
			steps[1].(map[string]any)["ordinal"] = steps[0].(map[string]any)["ordinal"]
		}, "share ordinal"},
		{"dangling dependency", func(doc map[string]any) {
			steps := doc["steps"].([]any)
			steps[0].(map[string]any)["dependencies"] = []any{"ghost.step"}
		}, `dependency "ghost.step" not found`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := definition.Decode(mutateJSON(t, data, tc.mutate))
			if err == nil {
				t.Fatalf("decode accepted tampered artifact (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %q", tc.want, err.Error())
			}
		})
	}
}

// TestEncodeRejectsMarkerAndIncoherentIR：MISSING_ENGINE_ADAPTER marker 定义
// 不得物化为 canonical 制品；kind/payload/物化维度不一致的 IR 拒绝编码。
func TestEncodeRejectsMarkerAndIncoherentIR(t *testing.T) {
	marked := compileWorkflow(t)
	marked.MissingEngineAdapter = true
	if _, err := definition.Encode(marked); err == nil {
		t.Error("encode accepted a MISSING_ENGINE_ADAPTER definition")
	}

	tampered := compileWorkflow(t)
	// entry.parse 的 ENGINE authority 与 AGENT 不一致。
	tampered.Steps[0].Header.Authority = "AGENT"
	data, err := definition.Encode(tampered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := definition.Decode(data); err == nil {
		t.Error("decode accepted an artifact with tampered authority")
	}

	unbound := compileWorkflow(t)
	unbound.Steps[0].Header.DefinitionVersion = "1"
	data, err = definition.Encode(unbound)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := definition.Decode(data); err == nil {
		t.Error("decode accepted an artifact with unbound step version")
	}

	if _, err := definition.Encode(nil); err == nil {
		t.Error("encode accepted nil definition")
	}
}

// TestDigestSeparationBasis：digest 只覆盖制品字节——同一定义重复编译/编码
// digest 不变；改变拓扑（增删依赖等语义变化）digest 必变。handler 实现字节
// 不进入制品。
func TestDigestSeparationBasis(t *testing.T) {
	stable := definition.Digest(encodeWorkflow(t))
	if again := definition.Digest(encodeWorkflow(t)); again != stable {
		t.Error("digest of the same definition changed between runs")
	}

	// 语义变化：给 report.cost 增加一条依赖——digest 必变。
	altered, err := definition.Compile(alteredWorkflow(), testWorkflow.Registry())
	if err != nil {
		t.Fatalf("compile altered workflow: %v", err)
	}
	alteredData, err := definition.Encode(altered)
	if err != nil {
		t.Fatalf("encode altered workflow: %v", err)
	}
	if definition.Digest(alteredData) == stable {
		t.Error("digest did not change after a semantic topology change")
	}
}

// alteredWorkflow 复制定义表并给 report.cost 增加 review.worker 依赖。
func alteredWorkflow() *definition.Definition {
	def := testWorkflow.Workflow()
	steps := make([]definition.Step, len(def.Steps))
	copy(steps, def.Steps)
	for i, s := range steps {
		cost, ok := s.(definition.LocalStep)
		if !ok || cost.ID != "report.cost" {
			continue
		}
		cost.Dependencies = append(cost.Dependencies, "review.worker")
		steps[i] = cost
	}
	return &definition.Definition{Version: def.Version, EntryNode: def.EntryNode, Steps: steps}
}
