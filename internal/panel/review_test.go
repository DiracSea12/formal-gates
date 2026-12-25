package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func panelReviewFixture(t *testing.T, status, severity string) (Backend, *app.Application, app.Run) {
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
	operation := panelExecution(t, f, id)
	evidence := workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: id, RequirementRevision: run.Review.RequirementRevision, Status: status, Message: "Original conclusion <script>must remain inert</script>", Findings: []review.Finding{{
		Title: "选项说明", Severity: severity, SeverityRationale: "The documented option cannot be used without its wording", Requirement: "AC-001",
		Message: "Original suggested option", NormalPath: "documented option", ActualError: "missing wording", SuggestedChange: "Describe the option",
		DeferralImpact: "The original consequence remains visible\n" + strings.Repeat("Complete original consequence remains readable without horizontal overflow. ", 70), Locations: []string{"requirements.md"},
		Verification: review.FindingVerification{Scope: "documented option", Severity: "option unusable", Causality: "wording absent", Reproduction: "read the option", Classification: "requirement"},
	}}}
	result, err := workflow.NewReviewWorkerResultEvent("review-result", id, host.Claude, "original-product-report", evidence)
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution = operation.Ref
	accepted, run, err := f.Submit(result)
	if err != nil {
		t.Fatal(err)
	}
	run = panelExecutionEnded(t, f, operation)

	if len(run.ReviewVerifications) != 1 || run.ReviewVerifications[0].Review.Message != evidence.Message {
		t.Fatalf("fixture did not reach original review verification: acceptance=%+v pending=%+v rejected=%+v reviews=%+v", accepted, run.PendingActions, run.RejectedResults, run.ReviewVerifications)
	}
	checks := []string{}
	for _, name := range review.RequiredVerificationChecks() {
		checks = append(checks, "Independent fixture checked "+name+" against the original source and declared normal scenario")
	}
	candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, Verification: checks, Findings: []workflow.ReviewFindingVerification{{Valid: false, Reason: "Independent advice disagrees but cannot delete the original user-visible concern"}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = f.SubmitControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return Backend{Application: testDependencies(), Root: root, Home: home}, f, run
}

func pendingPanelRequirement(t *testing.T, f *app.Application) {
	t.Helper()
	request, err := f.PrepareCurrentControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
}

func readPanelReviews(t *testing.T, endpoint, root, runID string) ReviewDocument {
	t.Helper()
	response, err := http.Get(endpoint + "/api/reviews?root=" + url.QueryEscape(root) + "&runId=" + url.QueryEscape(runID))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var document ReviewDocument
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatal("review read failed", response.StatusCode)
	}
	return document
}

func TestPanelReviewBusinessControlsHaveNoRoutes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, route := range []string{"/api/reviews/disposition", "/api/continuation/preview", "/api/continuation/confirm", "/api/requirement-change/keep"} {
		t.Run(route, func(t *testing.T) {
			b, f, run := panelReviewFixture(t, "PASS", "P3")
			input := map[string]any{"root": b.Root, "runId": run.RunID}
			decisions := []string{""}
			switch route {
			case "/api/reviews/disposition":
				action := run.Review.Actions[0]
				candidate := action.Candidates[0]
				finding := candidate.Findings[0]
				input["action"], input["resultDigest"], input["findingDigest"] = action.Action, candidate.ResultDigest, finding.Digest
				input["effectiveRevision"], input["reason"] = action.EffectiveRevision, "User supplied reason"
				decisions = []string{"CONFIRM", "DISMISS", "DEFER"}
			case "/api/continuation/preview", "/api/continuation/confirm":
				node := 0
				for index, target := range run.BusinessNodes {
					if target.Kind == "product-review" {
						node = index + 1
						break
					}
				}
				if node == 0 {
					t.Fatal("fixture has no original product review target")
				}
				input["node"], input["reason"] = node, "User requests revisiting the original product review"
				control, err := f.PrepareControl(app.ControlInput{Node: node, Reason: input["reason"].(string)})
				if err != nil || control.Continuation == nil {
					t.Fatal("cannot prepare the original continuation candidate", err)
				}
				if route == "/api/continuation/confirm" {
					input["digest"] = control.Continuation.Digest
				}
			case "/api/requirement-change/keep":
				pendingPanelRequirement(t, f)
				pending, err := f.Show()
				if err != nil || pending.PendingRequirementAsk == nil {
					t.Fatal("fixture has no original requirement request", err)
				}
				input["requestId"], input["revision"] = pending.PendingRequirementAsk.RequestID, pending.Revision
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			server, host, token := panelHTTPServer(t, b)
			path := filepath.Join(b.Root, app.EngineNamespace, run.RunID, "state.json")
			before := readText(t, path)
			for _, decision := range decisions {
				if decision != "" {
					input["decision"] = decision
				}
				body, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				for repeat := 0; repeat < 2; repeat++ {
					response := panelPost(t, server, host, token, route, string(body))
					response.Body.Close()
					if response.StatusCode != http.StatusNotFound {
						t.Fatalf("business route %s exists: %d", route, response.StatusCode)
					}
					if readText(t, path) != before {
						t.Fatal("unavailable panel control changed original workflow", route)
					}
				}
			}
			reopened, err := testDependencies().Open(b.Root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			after, err := reopened.Show()
			if err != nil {
				t.Fatal(err)
			}
			if after.Revision != current.Revision || after.NodeContinuation != nil || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
				t.Fatal("reopening changed pending business state")
			}
			document := readPanelReviews(t, server.URL, b.Root, run.RunID)
			want, _ := json.Marshal(current.Review)
			got, _ := json.Marshal(document.Review)
			if !bytes.Equal(got, want) {
				t.Fatal("read-only report dropped original review content")
			}
			want, _ = json.Marshal(current.PendingRequirementAsk)
			got, _ = json.Marshal(document.PendingRequirementAsk)
			if !bytes.Equal(got, want) {
				t.Fatal("pending requirement projection changed")
			}
			if readText(t, path) != before {
				t.Fatal("reading original report changed workflow")
			}
		})
	}
}

func TestPanelReviewReadsOriginalAcrossReopenAndChanges(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, f, run := panelReviewFixture(t, "PASS", "P3")
	server, _, _ := panelHTTPServer(t, b)
	original := readPanelReviews(t, server.URL, b.Root, run.RunID)
	candidate := original.Review.Actions[0].Candidates[0]
	finding := candidate.Findings[0]
	if candidate.Message != "Original conclusion <script>must remain inert</script>" || finding.Evidence.Message != "Original suggested option" || finding.Evidence.DeferralImpact == "" || !strings.Contains(candidate.OperatorVerification.Evidence, "valid=false") {
		t.Fatal("original report was concealed or replaced", candidate)
	}
	pendingPanelRequirement(t, f)
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for repeat := 0; repeat < 2; repeat++ {
		document := readPanelReviews(t, server.URL, b.Root, run.RunID)
		if document.PendingRequirementAsk == nil || document.PendingRequirementAsk.RequestID != current.PendingRequirementAsk.RequestID || document.Revision != current.Revision {
			t.Fatal("read did not follow the current original requirement request", document)
		}
		want, _ := json.Marshal(original.Review)
		got, _ := json.Marshal(document.Review)
		if !bytes.Equal(got, want) {
			t.Fatal("requirement wait changed original review evidence")
		}
	}
}

func TestPanelDOMReviewIsReadOnly(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	for _, width := range []int{1440, 390} {
		for _, test := range []struct {
			name, status, severity string
			requirementChange      bool
			prompt, count          string
		}{
			{name: "advisory report", status: "PASS", severity: "P3", prompt: "以下为程序保存的原始审查反馈及用户处置。"},
			{name: "report awaiting disposition", status: "FAIL", severity: "P1", prompt: "有 1 条意见等待你在当前宿主的专用确认窗口决定", count: "1"},
			{name: "requirement change", status: "PASS", severity: "P3", requirementChange: true, prompt: "沿原入口决定"},
		} {
			t.Run(fmt.Sprintf("%d/%s", width, test.name), func(t *testing.T) {
				b, f, run := panelReviewFixture(t, test.status, test.severity)
				if test.requirementChange {
					pendingPanelRequirement(t, f)
				}
				path := filepath.Join(b.Root, app.EngineNamespace, run.RunID, "state.json")
				before := readText(t, path)
				server, _ := startDomServer(t, b, nil, domProbeMiddleware(t, fmt.Sprintf("\nconst expectedPrompt=%q, expectedCount=%q;", test.prompt, test.count)+reviewReadOnlyProbe))
				window, err := server.NewWindow(b.Root, "", "", "")
				if err != nil {
					t.Fatal(err)
				}
				keepDomWindowAlive(t, server, window.ID)
				dump := cdpDOM(t, browser, window.URL, width, 900)
				t.Log(dump)
				domResults(t, dump)
				if readText(t, path) != before {
					t.Fatal("reading and reopening the panel changed business state")
				}
			})
		}
	}
}

const reviewReadOnlyProbe = `
(async () => {
const results=[], q=s=>document.querySelector(s), ok=(n,c)=>results.push((c?"PASS ":"FAIL ")+n);
const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return true;await new Promise(r=>setTimeout(r,50));}return false;};
try {
 await wait(()=>reviewDocument?.review?.actions[0]?.candidates.length && !q("#reviewPanel").hidden);
 const content=q("#reviewContent");
 ok("adopted review uses adopted label",dispositionLabel("CONFIRM")==="已采纳");
 ok("dismissed and deferred records display nonadoption",dispositionLabel("DISMISS")==="不采纳" && dispositionLabel("DEFER")==="不采纳");
 ok("new original feedback appears",!q("#reviewPanel").hidden && content.textContent.includes("Original suggested option"));
 ok("original conclusion is inert and independent advice remains separate",content.textContent.includes("<script>must remain inert</script>") && !q("#reviewContent script") && content.textContent.includes("valid=false"));
 ok("original consequence stays readable",content.textContent.includes("The original consequence remains visible"));
 const panel=q("#reviewPanel"), rect=panel.getBoundingClientRect(), close=q("#reviewClose").getBoundingClientRect();
 ok("long original feedback wraps inside viewport",rect.left>=0 && rect.right<=innerWidth+1 && close.bottom<=innerHeight && content.scrollWidth<=content.clientWidth+1 && content.scrollHeight>content.clientHeight);
 const source=[...content.querySelectorAll("details.review-details")].find(item=>item.querySelector("summary")?.textContent==="版本与来源");
 ok("full source identifiers remain available",!!source && !source.open && source.textContent.includes(reviewDocument.review.actions[0].candidates[0].resultDigest));
 ok("report offers no business controls",!q("#controlBtn") && !q("#reviewForm") && !q("#keepRequirement") && !q("#reviewContent select") && !q("#reviewContent button"));
 ok("only a waiting decision is prompted",q("#reviewStatus").textContent.includes(expectedPrompt) && q("#reviewCount").textContent===expectedCount && content.textContent.includes("专用确认窗口决定本条意见")===(expectedCount!==""));
 if(reviewDocument.pendingRequirementAsk) ok("pending requirement remains visible",!!q("#pendingRequirement") && q("#pendingRequirement").textContent.includes("需确认需求和方案变更"));
 const before=await api.get("/api/reviews?root="+encodeURIComponent(BOOT.root)+"&runId="+encodeURIComponent(reviewDocument.runId));
 q("#reviewClose").click();q("#reviewBtn").click();await loadReviews();
 const after=await api.get("/api/reviews?root="+encodeURIComponent(BOOT.root)+"&runId="+encodeURIComponent(reviewDocument.runId));
 ok("reopening retains exact current report and request",JSON.stringify(after)===JSON.stringify(before) && content.textContent.includes("Original suggested option"));
} catch(error) {ok("review read exception: "+error.stack,false);}
const output=document.createElement("pre");output.id="domresult";output.style.display="none";output.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(output);
})()
`

// TestPanelReviewPreviewServer serves a real isolated run for manual browser
// verification. It never calls a business model or modifies the user's run.
func TestPanelReviewPreviewServer(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if os.Getenv("PANEL_REVIEW_PREVIEW") != "1" {
		t.Skip("manual review preview")
	}
	b, _, run := panelReviewFixture(t, "PASS", "P3")
	server, err := NewServer(b.Home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	window, err := server.NewWindow(b.Root, "", "", "")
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
