package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/lifecycle"
)

func panelReviewFixture(t *testing.T, extraFindings ...review.Finding) (Backend, *facade.Facade, facade.Run) {
	t.Helper()
	home := panelHome(t)
	root, f, _ := panelRun(t, home)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	for action, pending := range run.PendingActions {
		if pending.ReviewSeries == review.ProductReview {
			id = action
			break
		}
	}
	if id == "" {
		t.Fatal("no original signed product-review action", run.Next)
	}
	receipt, err := protocol.NewSpawnReceiptEvent("review-source", id, "zcode", "review-source", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(receipt); err != nil {
		t.Fatal(err)
	}
	evidence := protocol.ReviewResultEvidence{Action: review.ProductReview, DispatchID: id, RequirementRevision: run.Review.RequirementRevision, Status: "PASS", Message: "Original conclusion <script>must remain inert</script>", Findings: []review.Finding{{Severity: "P3", Message: "Original suggested option", NormalPath: "documented option", ActualError: "missing wording", DeferralImpact: "The original consequence remains visible\n" + strings.Repeat("Complete original consequence remains readable without horizontal overflow. ", 70), Locations: []string{"requirements.md"}}}}
	evidence.Findings = append(evidence.Findings, extraFindings...)
	result, err := protocol.NewReviewWorkerResultEvent("review-result", id, "zcode", "original-product-report", evidence)
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := f.Submit(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.ObserveNativeCompletion(root, run.RunID, id, "zcode", "review-source"); err != nil {
		t.Fatal(err)
	}
	for index, edge := range []string{protocol.LifecycleStart, protocol.LifecycleStop} {
		lifecycle, err := protocol.NewLifecycleEventEvent(protocol.EventID("source-life-"+string(rune('a'+index))), "zcode", "review-source", edge)
		if err != nil {
			t.Fatal(err)
		}
		accepted, run, err = f.Submit(lifecycle)
		if err != nil {
			t.Fatal(err)
		}
	}

	if len(run.ReviewVerifications) != 1 || run.ReviewVerifications[0].Review.Message != evidence.Message {
		t.Fatalf("fixture did not reach original review verification: acceptance=%+v pending=%+v rejected=%+v reviews=%+v", accepted, run.PendingActions, run.RejectedResults, run.ReviewVerifications)
	}
	checks := []string{}
	for _, name := range review.RequiredVerificationChecks() {
		checks = append(checks, "Independent fixture checked "+name+" against the original source and declared normal scenario")
	}
	judgments := []protocol.ReviewFindingVerification{}
	for range evidence.Findings {
		judgments = append(judgments, protocol.ReviewFindingVerification{Valid: false, Reason: "Independent advice disagrees but cannot delete the original user-visible concern"})
	}
	candidate, err := f.PrepareControl(facade.ControlInput{ReviewVerification: &facade.ReviewVerificationInput{Result: 1, Verification: checks, Findings: judgments}})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = f.SubmitControl(candidate, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return Backend{Root: root, Home: home}, f, run
}

func TestPanelReviewUserDispositionPreservesOriginalAcrossReopen(t *testing.T) {
	b, f, run := panelReviewFixture(t)
	server, host, token := panelHTTPServer(t, b)
	response, err := http.Get(server.URL + "/api/reviews?runId=" + run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var doc ReviewDocument
	if err := json.NewDecoder(response.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 || len(doc.Review.Actions[0].Candidates) != 1 {
		t.Fatal("missing original review projection", doc)
	}
	action := doc.Review.Actions[0]
	candidate := action.Candidates[0]
	finding := candidate.Findings[0]
	if candidate.Message != "Original conclusion <script>must remain inert</script>" || finding.Evidence.Message != "Original suggested option" || finding.Evidence.DeferralImpact == "" || !strings.Contains(candidate.OperatorVerification.Evidence, "valid=false") {
		t.Fatal("report hid original evidence or replaced it with independent advice", candidate)
	}
	input := reviewDispositionRequest{RunID: run.RunID, Action: action.Action, ResultDigest: candidate.ResultDigest, FindingDigest: finding.Digest, EffectiveRevision: action.EffectiveRevision, Decision: "DEFER", Reason: "User intentionally postpones this suggestion and keeps its original consequence"}
	data, _ := json.Marshal(input)
	bad := panelPost(t, server, host, "wrong-token", "/api/reviews/disposition", string(data))
	bad.Body.Close()
	if bad.StatusCode != http.StatusForbidden {
		t.Fatal("disposition accepted without user panel session")
	}
	changed := input
	changed.FindingDigest = "another-finding"
	data, _ = json.Marshal(changed)
	rejected := panelPost(t, server, host, token, "/api/reviews/disposition", string(data))
	rejected.Body.Close()
	if rejected.StatusCode == 200 {
		t.Fatal("another finding was silently selected")
	}
	data, _ = json.Marshal(input)
	accepted := panelPost(t, server, host, token, "/api/reviews/disposition", string(data))
	if accepted.StatusCode != 200 {
		var detail any
		_ = json.NewDecoder(accepted.Body).Decode(&detail)
		accepted.Body.Close()
		t.Fatal("direct panel decision rejected", detail)
	}
	accepted.Body.Close()
	reopened, err := facade.Open(b.Root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := reopened.Show()
	if err != nil {
		t.Fatal(err)
	}
	settled := current.Review.Actions[0].Candidates[0]
	if settled.Message != candidate.Message || settled.Findings[0].Evidence.Message != finding.Evidence.Message || settled.Findings[0].Evidence.Severity != "P3" || settled.Findings[0].EffectiveDecision != "DEFER" || settled.Findings[0].DecisionReason != input.Reason || settled.Findings[0].Revised {
		t.Fatal("deferral concealed feedback or claimed repair", settled)
	}
	if original, err := f.Show(); err != nil || original.Review.Actions[0].Candidates[0].ResultDigest != candidate.ResultDigest {
		t.Fatal("original report identity changed", err)
	}
	repeated := panelPost(t, server, host, token, "/api/reviews/disposition", string(data))
	repeated.Body.Close()
	if repeated.StatusCode == 200 {
		t.Fatal("stale user disposition was silently applied twice")
	}
}

func TestPanelContinuationRequiresMatchingUserPreview(t *testing.T) {
	b, f, run := panelReviewFixture(t)
	server, host, token := panelHTTPServer(t, b)
	node := 0
	for index, target := range run.BusinessNodes {
		if target.Kind == "product-review" {
			node = index + 1
			break
		}
	}
	if node == 0 {
		t.Fatal("fixture has no normal review target", run.BusinessNodes)
	}
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	input := continuationRequest{RunID: run.RunID, Node: node, Reason: "User requests revisiting the exact original product review"}
	body, _ := json.Marshal(input)
	response := panelPost(t, server, host, token, "/api/continuation/preview", string(body))
	var preview protocol.NodeContinuationPreview
	if err := json.NewDecoder(response.Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 || preview.Digest == "" || preview.To.ID != run.BusinessNodes[node-1].ID {
		t.Fatal("preview did not identify the original target", response.StatusCode, preview)
	}
	unchanged, err := f.Show()
	if err != nil || unchanged.Revision != before.Revision {
		t.Fatal("viewing or cancelling a preview changed the workflow", err)
	}
	input.Digest = "different-preview"
	body, _ = json.Marshal(input)
	denied := panelPost(t, server, host, token, "/api/continuation/confirm", string(body))
	denied.Body.Close()
	if denied.StatusCode == 200 {
		t.Fatal("changed preview was accepted")
	}
	unchanged, err = f.Show()
	if err != nil || unchanged.Revision != before.Revision {
		t.Fatal("rejected preview wrote workflow state", err)
	}
	input.Digest = preview.Digest
	body, _ = json.Marshal(input)
	confirmed := panelPost(t, server, host, token, "/api/continuation/confirm", string(body))
	var detail any
	_ = json.NewDecoder(confirmed.Body).Decode(&detail)
	confirmed.Body.Close()
	if confirmed.StatusCode != 200 {
		t.Fatal("direct user confirmation rejected", detail)
	}
	reopened, err := facade.Open(b.Root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := reopened.Show()
	if err != nil {
		t.Fatal(err)
	}
	if current.NodeContinuation == nil || current.NodeContinuation.Preview.Digest != preview.Digest || current.NodeContinuation.Preview.To.ID != preview.To.ID {
		t.Fatal("confirmed continuation lost its original preview", current.NodeContinuation)
	}
}

func TestPanelIntakeContinuationCanKeepConfirmedRequirement(t *testing.T) {
	b, f, run := panelReviewFixture(t)
	server, host, token := panelHTTPServer(t, b)
	node := 0
	for index, target := range run.BusinessNodes {
		if target.Kind == "intake" {
			node = index + 1
			break
		}
	}
	if node == 0 {
		t.Fatal("no intake target", run.BusinessNodes)
	}
	preview, err := b.continuation(continuationRequest{RunID: run.RunID, Node: node}, false)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(continuationRequest{RunID: run.RunID, Node: node, Digest: preview.Digest, Reason: "Revisit the complete requirement"})
	response := panelPost(t, server, host, token, "/api/continuation/confirm", string(body))
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("intake continuation rejected", response.StatusCode)
	}
	current, err := f.Show()
	if err != nil || current.PendingRequirementAsk == nil || current.PendingRequirementAsk.Package != nil {
		t.Fatal("intake continuation did not await complete material", err, current.PendingRequirementAsk)
	}
	action := current.Review.Actions[0]
	candidate := action.Candidates[0]
	finding := candidate.Findings[0]
	disposition := reviewDispositionRequest{RunID: run.RunID, Action: action.Action, ResultDigest: candidate.ResultDigest, FindingDigest: finding.Digest, EffectiveRevision: action.EffectiveRevision, Decision: "DEFER", Reason: "User postpones the original suggestion"}
	if err := b.disposeReview(disposition); err == nil || !strings.Contains(err.Error(), protocol.CodeChangeBarrierActive) {
		t.Fatal("fixture did not reproduce the actual requirement barrier", err)
	}
	response, err = http.Get(server.URL + "/api/reviews?runId=" + run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Revision              uint64                            `json:"revision"`
		PendingRequirementAsk *facade.PendingRequirementAskFace `json:"pendingRequirementAsk"`
	}
	err = json.NewDecoder(response.Body).Decode(&document)
	response.Body.Close()
	if err != nil || document.PendingRequirementAsk == nil || document.PendingRequirementAsk.RequestID != current.PendingRequirementAsk.RequestID {
		t.Fatal("panel hides the pending requirement decision and its return path", err, document)
	}
	keep := map[string]any{"runId": run.RunID, "requestId": document.PendingRequirementAsk.RequestID, "revision": document.Revision}
	body, _ = json.Marshal(keep)
	response = panelPost(t, server, host, "wrong-token", "/api/requirement-change/keep", string(body))
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatal("keeping original requirement accepted without user panel session")
	}
	for _, stale := range []map[string]any{
		{"runId": run.RunID, "requestId": "another-request", "revision": document.Revision},
		{"runId": run.RunID, "requestId": document.PendingRequirementAsk.RequestID, "revision": document.Revision - 1},
	} {
		body, _ = json.Marshal(stale)
		response = panelPost(t, server, host, token, "/api/requirement-change/keep", string(body))
		response.Body.Close()
		unchanged, err := f.Show()
		if response.StatusCode == 200 || err != nil || unchanged.Revision != current.Revision {
			t.Fatal("stale return changed the current requirement Ask", response.StatusCode, err)
		}
	}
	body, _ = json.Marshal(keep)
	response = panelPost(t, server, host, token, "/api/requirement-change/keep", string(body))
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("user cannot keep the confirmed requirement", response.StatusCode)
	}
	reopened, err := facade.Open(b.Root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := reopened.Show()
	if err != nil || kept.PendingRequirementAsk != nil || kept.Review.RequirementRevision != current.Review.RequirementRevision {
		t.Fatal("keeping original requirement did not lift its barrier", err, kept.PendingRequirementAsk)
	}
	response = panelPost(t, server, host, token, "/api/requirement-change/keep", string(body))
	response.Body.Close()
	afterRepeat, err := f.Show()
	if response.StatusCode == 200 || err != nil || afterRepeat.Revision != kept.Revision {
		t.Fatal("repeated keep wrote another decision", response.StatusCode, err)
	}
	if err := b.disposeReview(disposition); err != nil {
		t.Fatal("original feedback remains blocked after user kept the original requirement", err)
	}
	settled, err := reopened.Show()
	if err != nil {
		t.Fatal(err)
	}
	original := settled.Review.Actions[0].Candidates[0]
	if original.ResultDigest != candidate.ResultDigest || original.Message != candidate.Message || original.Findings[0].EffectiveDecision != "DEFER" || original.Findings[0].Revised || original.Findings[0].Evidence.Message != finding.Evidence.Message {
		t.Fatal("return path concealed or revised original feedback", original)
	}
}

// TestPanelReviewPreviewServer serves a real isolated run for manual browser
// verification. It never calls a business model or modifies the user's run.
func TestPanelReviewPreviewServer(t *testing.T) {
	if os.Getenv("PANEL_REVIEW_PREVIEW") != "1" {
		t.Skip("manual review preview")
	}
	b, _, run := panelReviewFixture(t)
	server, err := NewServer(b)
	if err != nil {
		t.Fatal(err)
	}
	window, err := server.NewWindow("")
	if err != nil {
		t.Fatal(err)
	}
	if err := server.launchBrowser(window); err != nil {
		t.Fatal(err)
	}
	info := map[string]any{"url": window.URL, "root": b.Root, "home": b.Home, "runId": run.RunID}
	data, _ := json.MarshalIndent(info, "", "  ")
	if destination := os.Getenv("PANEL_REVIEW_PREVIEW_INFO"); destination != "" {
		if err := os.WriteFile(destination, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println("REVIEW_PREVIEW=" + string(data))
	if err := server.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPanelDOMReviewAndUserContinuation(t *testing.T) {
	browser := panelBrowser(t)
	for _, width := range []int{1440, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			b, f, _ := panelReviewFixture(t)
			server, _ := startDomServer(t, b, nil, domProbeMiddleware(t, reviewUserControlProbe))
			window, err := server.NewWindow("")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			dump := cdpDOM(t, browser, window.URL, width, 900)
			t.Log(dump)
			domResults(t, dump)
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			finding := run.Review.Actions[0].Candidates[0].Findings[0]
			if finding.EffectiveDecision != "DEFER" || finding.Revised || finding.DecisionReason != "User postpones the original suggestion" || run.NodeContinuation == nil {
				t.Fatal("browser controls did not reach original engine state", finding, run.NodeContinuation)
			}
		})
	}
}

const reviewUserControlProbe = `
(async () => {
const results=[], q=s=>document.querySelector(s), ok=(n,c)=>results.push((c?"PASS ":"FAIL ")+n);
const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return true;await new Promise(r=>setTimeout(r,50));}return false;};
const finish=()=>{const output=document.createElement("pre");output.id="domresult";output.style.display="none";output.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(output);};
try {
 await wait(()=>reviewDocument?.review?.actions[0]?.candidates.length && !q("#reviewPanel").hidden);
 ok("new original feedback appears without parent relay",!q("#reviewPanel").hidden && q("#reviewContent").textContent.includes("Original suggested option"));
 ok("original conclusion is inert and independent advice remains separate",q("#reviewContent").textContent.includes("<script>must remain inert</script>") && !q("#reviewContent script") && q("#reviewContent").textContent.includes("valid=false"));
 ok("original consequence stays readable",q("#reviewContent").textContent.includes("The original consequence remains visible"));
 const panel=q("#reviewPanel"), rect=panel.getBoundingClientRect(), close=q("#reviewClose").getBoundingClientRect(), content=q("#reviewContent");
 ok("long original feedback wraps and controls remain inside viewport",rect.left>=0 && rect.right<=innerWidth+1 && close.bottom<=innerHeight && content.scrollWidth<=content.clientWidth+1 && content.scrollHeight>content.clientHeight);
 const select=q("#reviewContent select"); select.value="DEFER";select.dispatchEvent(new Event("change",{bubbles:true}));
 q("#reviewReason").value="User postpones the original suggestion"; q("#reviewForm button").click();
 await wait(()=>q("#reviewContent").textContent.includes("已搁置"));
 ok("direct user disposition reaches actual backend",q("#reviewContent").textContent.includes("已搁置") && q("#reviewContent").textContent.includes("User postpones the original suggestion") && q("#reviewContent").textContent.includes("Original suggested option"));
 q("#reviewClose").click();q("#controlBtn").click();await wait(()=>q(".control-dialog"));
 let dialog=q(".control-dialog"); dialog.querySelector("textarea").value="User requests revisiting product review";
 dialog.querySelector(".pri").click();await wait(()=>!q(".control-preview").hidden);
 const before=await api.get("/api/reviews?runId="+reviewDocument.runId);
 ok("impact preview is bounded and requires a second action",dialog.querySelector(".pri").textContent.includes("确认执行") && q(".control-preview").getBoundingClientRect().height <= innerHeight*.41);
 dialog.querySelector(".bs .b").click();
 const cancelled=await api.get("/api/reviews?runId="+reviewDocument.runId);
 ok("cancel leaves workflow unchanged",cancelled.revision===before.revision && !q(".control-dialog"));
 q("#controlBtn").click();await wait(()=>q(".control-dialog"));dialog=q(".control-dialog");dialog.querySelector("textarea").value="User requests revisiting product review";
 dialog.querySelector(".pri").click();await wait(()=>!q(".control-preview").hidden);dialog.querySelector(".pri").click();await wait(()=>!q(".control-dialog"));
 const changed=await api.get("/api/reviews?runId="+reviewDocument.runId);
 ok("retry after cancel executes only confirmed operation",!q(".control-dialog") && changed.revision>before.revision);
} catch(error) {ok("review and user control exception: "+error.stack,false);}
finish();
})()
`

func TestPanelDOMIntakeContinuationKeepsOriginalFeedback(t *testing.T) {
	browser := panelBrowser(t)
	b, f, _ := panelReviewFixture(t)
	server, _ := startDomServer(t, b, nil, domProbeMiddleware(t, intakeReturnProbe))
	window, err := server.NewWindow("")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 390, 900)
	t.Log(dump)
	domResults(t, dump)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	finding := run.Review.Actions[0].Candidates[0].Findings[0]
	if run.PendingRequirementAsk != nil || finding.EffectiveDecision != "DEFER" || finding.Revised || finding.DecisionReason != "User postpones the original suggestion" {
		t.Fatal("browser did not release the requirement barrier and retain the actual user feedback decision", run.PendingRequirementAsk, finding)
	}
}

const intakeReturnProbe = `
(async () => {
const results=[], q=s=>document.querySelector(s), ok=(n,c)=>results.push((c?"PASS ":"FAIL ")+n);
const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return true;await new Promise(r=>setTimeout(r,50));}return false;};
try {
 await wait(()=>reviewDocument?.nodes.length && !q("#reviewPanel").hidden);
 q("#reviewClose").click();q("#controlBtn").click();await wait(()=>q(".control-dialog"));
 const dialog=q(".control-dialog"), select=dialog.querySelector("select");
 select.value=String(reviewDocument.nodes.findIndex(node=>node.kind==="intake")+1);select.dispatchEvent(new Event("change"));
 dialog.querySelector("textarea").value="Revisit the complete requirement";
 dialog.querySelector(".pri").click();await wait(()=>!q(".control-preview").hidden);dialog.querySelector(".pri").click();
 await wait(()=>q("#pendingRequirement") && !q("#reviewPanel").hidden);
 ok("accepted intake request shows incomplete material and actual return choice",q("#pendingRequirement")?.textContent.includes("需完整需求和方案确认") && q("#keepRequirement") && q("#reviewForm").hidden && q("#reviewContent select").disabled);
 const before=await api.get("/api/reviews?runId="+reviewDocument.runId);
 q("#reviewClose").click();q("#controlBtn").click();await wait(()=>!q("#reviewPanel").hidden);
 const closed=await api.get("/api/reviews?runId="+reviewDocument.runId);
 ok("closing preserves the pending Ask and workflow controls reopen it",before.revision===closed.revision && closed.pendingRequirementAsk?.requestId===before.pendingRequirementAsk?.requestId && !q(".control-dialog"));
 q("#keepRequirement").click();await wait(()=>!q("#pendingRequirement") && !q("#reviewForm").hidden);
 ok("explicit keep restores original feedback decisions",!reviewDocument.pendingRequirementAsk && !q("#reviewContent select").disabled && q("#reviewContent").textContent.includes("Original suggested option"));
 const choice=q("#reviewContent select");choice.value="DEFER";choice.dispatchEvent(new Event("change"));
 q("#reviewReason").value="User postpones the original suggestion";q("#reviewForm button").click();await wait(()=>q("#reviewContent").textContent.includes("已搁置"));
 q("#reviewClose").click();q("#reviewBtn").click();await loadReviews();
 ok("reopened feedback keeps original concern and actual user deferral",q("#reviewContent").textContent.includes("Original suggested option") && q("#reviewContent").textContent.includes("User postpones the original suggestion") && q("#reviewContent").textContent.includes("已搁置"));
} catch(error) {ok("intake return exception: "+error.stack,false);}
const output=document.createElement("pre");output.id="domresult";output.style.display="none";output.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(output);
})()
`
