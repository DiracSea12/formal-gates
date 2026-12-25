package workflow

import "testing"

// checkReplaced reports whether an unstarted check is to be withdrawn.
func checkReplaced(t *testing.T, s *State, intent HostActionIntent) bool {
	t.Helper()
	withdrawal, err := s.NativeWithdrawal(intent, nil)
	if err != nil {
		t.Fatal(err)
	}
	return withdrawal != nil && withdrawal.RequiresUnclaimedCheck
}

// The dispatch binding identifies whether a signed check was replaced.
func TestCheckReplacedByDispatchBinding(t *testing.T) {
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
	if checkReplaced(t, s, intent) {
		t.Fatal("current check was classified as replaced")
	}
	// 重新派发同一 action：派发绑定变化后旧结果不再当前，检查随之作废。
	stale := p.Binding
	stale.WorkspaceID = "edit-restarted"
	s.DispatchBindings["edit-action"] = stale
	if !checkReplaced(t, s, intent) {
		t.Fatal("replaced dispatch was not recognized")
	}
	s.DispatchBindings["edit-action"] = p.Binding
	s.ObsoleteActions = map[string]ObsoleteAction{"edit-action": {}}
	if !checkReplaced(t, s, intent) {
		t.Fatal("retired dispatch was not recognized")
	}
}

// A check outside the plan for a while is signed again once the plan holds it,
// unless it had started: its receipt then answers for the check.
func TestCheckReturningToThePlanIsSignedAgainOrKeepsItsReceipt(t *testing.T) {
	t.Parallel()
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "unstarted", true: "started"}[started], func(t *testing.T) {
			t.Parallel()
			s, _, _ := developmentCheckState(t)
			addDevelopmentSource(t, s)
			s.ReconciledEffects = map[string]ReconciledEffect{}
			e := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
			sign := func(revision uint64) HostActionIntent {
				t.Helper()
				p, ready := s.nextCheckParameters("edit-action")
				if made, err := e.advanceDevelopmentChecks(s, revision); err != nil || !made || !ready {
					t.Fatal("the planned check was not signed", ready, made, err)
				}
				intent := s.latestNativeIntent("check:" + digestOfCanonical(p))
				if checkReplaced(t, s, intent) {
					t.Fatal("a check was signed outside the plan")
				}
				return intent
			}
			first := sign(2)
			binding := s.DispatchBindings["edit-action"]
			replaced := binding
			replaced.WorkspaceID = "edit-restarted"
			s.DispatchBindings["edit-action"] = replaced
			if !checkReplaced(t, s, first) {
				t.Fatal("a check outside the plan is not withdrawn")
			}
			if started {
				p, err := checkParameters(first)
				if err != nil {
					t.Fatal(err)
				}
				recorded := addCheckReceipt(t, s, p, 0)
				receipt := s.HostActionReceipts[recorded.ActionID]
				delete(s.PendingHostActions, recorded.ActionID)
				delete(s.HostActionReceipts, recorded.ActionID)
				evidence, err := s.validateNativeCheckReceipt(recorded, p, receipt)
				if err != nil {
					t.Fatal(err)
				}
				evidence.ParametersDigest = first.PayloadDigest
				receipt.ActionID = first.ActionID
				if receipt.AdapterEvidence.Values, err = normalizeHostActionParams(evidence); err != nil {
					t.Fatal(err)
				}
				s.HostActionReceipts[first.ActionID] = receipt
				if err := e.applyNativeReceipt(s, first, receipt); err != nil {
					t.Fatal(err)
				}
				s.retireNative(first, "FULFILLED", receipt.Digest, nil, 3)
			} else {
				s.retireNative(first, "SUPERSEDED", "", nil, 3)
			}
			s.DispatchBindings["edit-action"] = binding
			next := sign(4)
			if again := next.Correlation == first.Correlation; again == started || next.ActionID == first.ActionID {
				t.Fatalf("returning check: started=%t signed again=%t", started, again)
			}
		})
	}
}
