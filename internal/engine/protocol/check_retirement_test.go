package protocol

import "testing"

// The dispatch binding identifies whether a signed check was superseded.
func TestCheckSupersededByDispatchBinding(t *testing.T) {
	t.Parallel()
	s, batch, _ := developmentCheckState(t)
	addDevelopmentSource(t, s)
	s.ReconciledEffects = map[string]ReconciledEffect{}
	p, ready := s.nextCheckParameters("edit-action")
	if !ready || len(batch.Checks) == 0 {
		t.Fatal("check source is not ready")
	}
	raw, err := normalizeHostActionParams(p)
	if err != nil {
		t.Fatal(err)
	}
	intent := HostActionIntent{ActionID: p.Check.ID, Adapter: &AdapterHostAction{Operation: "op.check", Params: raw}, PayloadDigest: p.Check.ID + "-digest"}
	s.PendingHostActions[intent.ActionID] = intent
	if s.CheckSuperseded(intent) {
		t.Fatal("current check was classified as replaced")
	}
	// 重新派发同一 action：派发绑定变化后旧结果不再当前，检查随之作废。
	stale := p.Binding
	stale.WorkspaceID = "edit-restarted"
	s.DispatchBindings["edit-action"] = stale
	if !s.CheckSuperseded(intent) {
		t.Fatal("replaced dispatch was not recognized")
	}
	s.DispatchBindings["edit-action"] = p.Binding
	s.ObsoleteActions = map[string]ObsoleteAction{"edit-action": {}}
	if !s.CheckSuperseded(intent) {
		t.Fatal("retired dispatch was not recognized")
	}
}

// A missing result does not prove that the original dispatch was replaced.
func TestCheckNotSupersededByMissingResult(t *testing.T) {
	t.Parallel()
	s, _, _ := developmentCheckState(t)
	addDevelopmentSource(t, s)
	s.ReconciledEffects = map[string]ReconciledEffect{}
	p, ready := s.nextCheckParameters("edit-action")
	if !ready {
		t.Fatal("check source is not ready")
	}
	raw, err := normalizeHostActionParams(p)
	if err != nil {
		t.Fatal(err)
	}
	intent := HostActionIntent{ActionID: p.Check.ID, Adapter: &AdapterHostAction{Operation: "op.check", Params: raw}, PayloadDigest: p.Check.ID + "-digest"}
	s.PendingHostActions[intent.ActionID] = intent
	delete(s.Results, p.SourceActionID)
	if s.CheckSuperseded(intent) {
		t.Fatal("missing source result was treated as a replacement")
	}
	if _, pending := s.PendingHostActions[intent.ActionID]; !pending {
		t.Fatal("waiting check was removed")
	}
}
