package app

import (
	"encoding/json"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestRejectedNativeProposalRetainsOriginalIncrementalInput(t *testing.T) {
	d := startValidationDriver(t, nil)
	passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
	s := driverState(t, d)
	id := ""
	for key, p := range s.PendingActions() {
		if p.ReviewSeries == review.StartReadiness {
			id = key
		}
	}
	in, ok := s.WorkerInput(id, d.f.definition)
	if !ok {
		t.Fatal("original input missing")
	}
	raw := []byte(`{"findings":[],"granularityReview":{"reason":"coherent plan","batches":[{"subtasks":[{"description":"implement public entry"}],"dod":[{"description":"public entry works"}],"deliverable":"original rejected proposal","publicEntry":"./app","newArtifacts":["app.go"],"interfaces":"public","stateBoundary":"run","risk":"local","rollback":"revert","recovery":"resume","handoff":"complete","contextCost":"one duty","executionRequirements":["NATIVE_COMMAND"],"checks":[{"goal":"build","purpose":"FULL_BUILD"}],"dependsOn":[1]}],"verificationTier":"FINAL"}}`)
	_, decodeErr := worker.DecodeResultWithFacts(in, d.eventID(), raw, "native-original", nil, nil)
	if decodeErr == nil || !strings.Contains(decodeErr.Error(), "batch-1 → batch-1") {
		t.Fatalf("expected graph rejection, got %v", decodeErr)
	}
	ref := claimGateWorker(t, d, d.issuedMaterial(id))
	operation, err := fixtureExecution(t, d.f, ref.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	directory := operation.Directory
	invocation, err := d.f.readNativeWorkerInvocation(directory)
	if err != nil {
		t.Fatal(err)
	}
	source := map[string]any{"session": id}
	verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
		if provider != invocation.provider || path != directory || actual["session"] != id {
			t.Fatal("source identity changed")
		}
		return worker.ResultSource{Answer: raw, Digest: "sha256:" + digestOf(string(raw)), Identity: id}, nil
	}
	eventID := d.eventID()
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	accepted, run, _, err := d.f.submitWorkerResult(eventID, ref, directory, source, verify, *ended.Execution)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	if accepted.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("invalid original proposal advanced the review", accepted)
	}
	before := driverState(t, d)
	repeated, _, err := d.f.SubmitWorkerResult(eventID, ref, directory, source, verify)
	if err != nil || !reflect.DeepEqual(repeated, accepted) || !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("duplicate native result changed the original rejection", err)
	}
	d.drive()
	d.reopen()
	s = driverState(t, d)
	for key, p := range s.PendingActions() {
		if p.ReviewSeries != review.StartReadiness {
			continue
		}
		next, ok := s.WorkerInput(key, d.f.definition)
		if !ok {
			t.Fatal("retry input missing")
		}
		if next.ApprovedPlan == nil || next.PlanRedo == nil || !strings.Contains(next.PlanRedo.Reason, "batch-1 → batch-1") {
			t.Fatal("normal native rejection lost original proposal or cause", next.PlanRedo)
		}
		if next.ApprovedPlan.Batches[0].Deliverable != "original rejected proposal" || !reflect.DeepEqual(next.ApprovedPlan.Batches[0].DependsOn, []string{next.ApprovedPlan.Batches[0].ID}) {
			t.Fatal("rejected proposal values or original references changed")
		}
		frozen := d.issuedMaterial(key)
		var material worker.Material
		stored, err := os.ReadFile(frozen.Path)
		if err != nil || json.Unmarshal(stored, &material) != nil || !reflect.DeepEqual(material.Input.ApprovedPlan, next.ApprovedPlan) {
			t.Fatal("frozen retry material differs from original proposal", err)
		}
		rejected, err := worker.DecodeResultWithFacts(material.Input, d.eventID(), []byte(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"risk":"unrelated rewrite"}]}}`), "verified-retry", nil, nil)
		if err == nil || rejected.Result == nil || rejected.Result.InvalidReason == "" || !strings.Contains(err.Error(), "without a reason") {
			t.Fatal("retry silently rewrote an unaffected field", err)
		}
		corrected, err := worker.DecodeResultWithFacts(material.Input, d.eventID(), []byte(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"dependsOn":[],"reason":"Remove the self-dependency reported in the original rejection; retain every other contract field."}]}}`), "verified-corrected-retry", nil, nil)
		if err != nil || corrected.Result.InvalidReason != "" || corrected.Result.Review == nil {
			t.Fatal("localized correction was not accepted by decoding", err)
		}
		plan := corrected.Result.Review.GranularityReview
		unchanged := next.ApprovedPlan.Batches[0]
		unchanged.DependsOn = []string{}
		if !reflect.DeepEqual(unchanged, plan.Batches[0]) || len(plan.Notes) != 1 {
			t.Fatal("localized correction rewrote unaffected proposal fields")
		}
		return
	}
	t.Fatal("retry missing")
}
