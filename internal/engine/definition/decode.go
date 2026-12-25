package definition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// decode.go 承载 Decode 的 wire→IR 方向：单步重组与 payload 严格解析。
// payload 判别按公共头 kind 路由（与 encode 侧 switch 对称），每变体单独
// DisallowUnknownFields 解析——closed world 不被未知字段穿透。

// stepFromWire 把单步 wire 重组为 CompiledStep；checkCoherence 复核步骤
// 携带的 definitionVersion 与制品信封一致。
func stepFromWire(sw *stepWire) (*CompiledStep, error) {
	kind := StepKind(sw.Kind)
	if _, ok := kindProfiles[kind]; !ok {
		return nil, fmt.Errorf("encoder: step %q: unknown kind %q", sw.ID, sw.Kind)
	}
	cs := &CompiledStep{
		Header: CompiledHeader{
			ID:                StepID(sw.ID),
			NodeID:            NodeID(sw.NodeID),
			Ordinal:           sw.Ordinal,
			Kind:              kind,
			DefinitionVersion: DefinitionVersion(sw.DefinitionVersion),
			Authority:         DecisionAuthority(sw.Authority),
			Runner:            RunnerKind(sw.Runner),
		},
	}
	if len(sw.Dependencies) > 0 {
		cs.Header.Dependencies = stepIDs(sw.Dependencies)
	}
	if sw.IO == nil {
		return nil, fmt.Errorf("encoder: step %q: kind %s requires an io block", sw.ID, kind)
	}
	cs.IO = ioFromWire(sw.IO)
	payload, err := payloadFromWire(sw)
	if err != nil {
		return nil, err
	}
	cs.Payload = payload
	return cs, nil
}

func ioFromWire(w *ioWire) IO {
	out := IO{InputCodec: CodecID(w.InputCodec), OutputCodec: CodecID(w.OutputCodec)}
	if len(w.Preconditions) > 0 {
		out.Preconditions = predicateRefs(w.Preconditions)
	}
	if len(w.Postconditions) > 0 {
		out.Postconditions = predicateRefs(w.Postconditions)
	}
	return out
}

func predicateRefs(wire []predicateWire) []PredicateRef {
	out := make([]PredicateRef, 0, len(wire))
	for _, p := range wire {
		out = append(out, PredicateRef{ID: PredicateID(p.ID), Negated: p.Negated})
	}
	return out
}

func stepIDs(ids []string) []StepID {
	out := make([]StepID, 0, len(ids))
	for _, id := range ids {
		out = append(out, StepID(id))
	}
	return out
}

// payloadFromWire 是 decode 侧唯一变体感知点：按 kind 严格解析 payload。
// raw 必须是 JSON 对象；每变体单独 DisallowUnknownFields。
func payloadFromWire(sw *stepWire) (payload, error) {
	raw := sw.Payload
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("encoder: step %q: payload must be a %s object, got null", sw.ID, sw.Kind)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	bad := func(err error) error {
		return fmt.Errorf("encoder: step %q: decode %s payload: %w", sw.ID, sw.Kind, err)
	}
	switch StepKind(sw.Kind) {
	case KindLocal:
		var w localPayloadWire
		if err := dec.Decode(&w); err != nil {
			return nil, bad(err)
		}
		return localPayloadFromWire(&w), nil
	case KindHostAction:
		var w hostPayloadWire
		if err := dec.Decode(&w); err != nil {
			return nil, bad(err)
		}
		return CompiledHostActionStep{
			Handler: HandlerID(w.Handler), Boundary: HostBoundaryReason(w.Boundary),
			Operation: OperationID(w.Operation), Schema: SchemaID(w.Schema), Timeout: time.Duration(w.TimeoutNs),
		}, nil
	case KindAgent:
		var w agentPayloadWire
		if err := dec.Decode(&w); err != nil {
			return nil, bad(err)
		}
		return agentPayloadFromWire(&w), nil
	default:
		return nil, fmt.Errorf("encoder: step %q: unknown kind %q", sw.ID, sw.Kind)
	}
}

func localPayloadFromWire(w *localPayloadWire) CompiledLocalStep {
	return CompiledLocalStep{
		Handler: HandlerID(w.Handler), Timeout: time.Duration(w.TimeoutNs), Retry: retryFromWire(w.Retry),
	}
}

func agentPayloadFromWire(w *agentPayloadWire) CompiledAgentStep {
	return CompiledAgentStep{
		Handler: HandlerID(w.Handler), Reason: NonProgrammableReason(w.Reason),
		ReviewSeries: ReviewSeriesAction(w.ReviewSeries),
		Timeout:      time.Duration(w.TimeoutNs),
	}
}

func retryFromWire(w *retryWire) *RetryPolicy {
	if w == nil {
		return nil
	}
	r := RetryPolicy{MaxAttempts: w.MaxAttempts, Backoff: time.Duration(w.BackoffNs)}
	return &r
}
