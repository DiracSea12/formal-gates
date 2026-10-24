package panel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
)

func TestReviewWindowPreservesOriginalAskAcrossCancelAndReopen(t *testing.T) {
	b, f, run := panelReviewFixture(t)
	server, _, _ := startPanelServer(t, b)
	input := ReviewWindow{RunID: run.RunID}
	window, reused, err := server.openWindowFor("", &input)
	if err != nil || reused {
		t.Fatal("original pending review was not presented", err)
	}
	duplicate, reused, err := server.openWindowFor("", &input)
	if err != nil || !reused || duplicate.ID != window.ID {
		t.Fatal("same review created overlapping windows", err)
	}
	page := panelGet(t, server, "/?window="+window.ID)
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != 200 || !strings.Contains(string(body), "审查意见确认") || strings.Contains(string(body), `id="canvas"`) || strings.Contains(string(body), `id="libBtn"`) {
		t.Fatal("review opened configuration editing", string(body))
	}
	response := panelGet(t, server, "/api/review-prompt?window="+window.ID)
	var original reviewPrompt
	if err := json.NewDecoder(response.Body).Decode(&original); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if original.RequestID != run.PendingAsks[0].RequestID || original.Message != run.Review.Actions[0].Candidates[0].Message || original.Finding.DeferralImpact != run.Review.Actions[0].Candidates[0].Findings[0].Evidence.DeferralImpact {
		t.Fatal("prompt changed original report or decision identity", original)
	}
	server.closeWindow(window.session, Result{Status: "cancelled"})
	unchanged, err := f.Show()
	if err != nil || unchanged.Revision != run.Revision || unchanged.PendingAsks[0].RequestID != original.RequestID {
		t.Fatal("closing the window disposed the opinion", err)
	}
	window, reused, err = server.openWindowFor("", &input)
	if err != nil || reused {
		t.Fatal("cancelled original Ask could not be reopened", err)
	}
	choice := reviewDispositionRequest{RunID: original.RunID, RequestID: original.RequestID, Action: original.Action, ResultDigest: original.ResultDigest, FindingDigest: original.FindingDigest, EffectiveRevision: original.EffectiveRevision, Decision: "DEFER", Reason: "User keeps the original suggestion and its complete consequences"}
	encoded, _ := json.Marshal(choice)
	accepted := serverPost(t, server, "/api/reviews/disposition", string(encoded))
	accepted.Body.Close()
	if accepted.StatusCode != http.StatusOK {
		t.Fatal("dedicated prompt did not use actual business disposition", accepted.StatusCode)
	}
	current, err := f.Show()
	if err != nil || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DEFER" || current.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("actual user answer was not preserved", err)
	}
	stale := serverPost(t, server, "/api/reviews/disposition", string(encoded))
	stale.Body.Close()
	if stale.StatusCode == http.StatusOK {
		t.Fatal("duplicate old prompt changed the decision")
	}
	response = panelGet(t, server, "/api/review-prompt?window="+window.ID)
	response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		t.Fatal("completed review still offers a decision", response.StatusCode)
	}
	if _, _, err := server.openWindowFor("", &input); err == nil {
		t.Fatal("completed report opened another review prompt")
	}
}

func TestReviewWindowQueuesOriginalFindingsWithinOneRunWindow(t *testing.T) {
	b, f, run := panelReviewFixture(t, review.Finding{Severity: "P3", Message: "Another original suggestion", NormalPath: "read documented command", ActualError: "another missing detail", Locations: []string{"requirements.md"}})
	server, _, _ := startPanelServer(t, b)
	input := ReviewWindow{RunID: run.RunID}
	window, _, err := server.openWindowFor("", &input)
	if err != nil {
		t.Fatal(err)
	}
	first, err := b.ReviewPrompt(input)
	if err != nil {
		t.Fatal(err)
	}
	choice := reviewDispositionRequest{RunID: first.RunID, RequestID: first.RequestID, Action: first.Action, ResultDigest: first.ResultDigest, FindingDigest: first.FindingDigest, EffectiveRevision: first.EffectiveRevision, Decision: "DEFER", Reason: "User postpones only this original suggestion"}
	if err := b.disposeReview(choice); err != nil {
		t.Fatal(err)
	}
	second, err := b.ReviewPrompt(input)
	if err != nil || first.RequestID == second.RequestID || first.FindingDigest == second.FindingDigest {
		t.Fatal("next original finding was not projected", err, first, second)
	}
	duplicate, reused, err := server.openWindowFor("", &input)
	if err != nil || !reused || duplicate.ID != window.ID {
		t.Fatal("another opinion in the same run opened an overlapping window", err)
	}
	current, err := f.Show()
	if err != nil || len(current.PendingAsks) != 1 || current.PendingAsks[0].RequestID != second.RequestID {
		t.Fatal("first choice consumed another original Ask", err, current.PendingAsks)
	}
	if err := b.disposeReview(choice); err == nil {
		t.Fatal("first finding replay disposed the next finding")
	}
}

func TestReviewWindowDOMUsesOriginalDecisionAndKeepsControlsVisible(t *testing.T) {
	browser := panelBrowser(t)
	for _, width := range []int{1280, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			b, f, run := panelReviewFixture(t)
			script, err := ui.ReadFile("ui/review.js")
			if err != nil {
				t.Fatal(err)
			}
			middleware := func(next http.Handler) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("GET /review.js", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/javascript")
					w.Write(script)
					w.Write([]byte(reviewWindowDOMProbe))
				})
				mux.Handle("/", next)
				return mux
			}
			server, _ := startDomServer(t, b, nil, middleware)
			window, _, err := server.openWindowFor("", &ReviewWindow{RunID: run.RunID})
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			dir, err := filepath.Abs("../../.gates/tmp/review-confirmation")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			dump := cdpDOM(t, browser, window.URL, width, 720, filepath.Join(dir, fmt.Sprintf("review-window-%d.png", width)))
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("review-window-%d-dom.log", width)), []byte(dump), 0600); err != nil {
				t.Fatal(err)
			}
			t.Log(dump)
			domResults(t, dump)
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			finding := current.Review.Actions[0].Candidates[0].Findings[0]
			if finding.EffectiveDecision != "DEFER" || finding.DecisionReason != "User preserves this original suggestion" || finding.Revised {
				t.Fatal("actual browser choice did not reach original state", finding)
			}
		})
	}
}

const reviewWindowDOMProbe = `
(async()=>{
const results=[],q=s=>document.querySelector(s),ok=(n,c)=>results.push((c?"PASS ":"FAIL ")+n),wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,50));}throw new Error("feedback not ready");};
try{
await wait(()=>prompt && q("#content").textContent.includes("Original suggested option"));
ok("dedicated confirmation contains no configuration editor",!q("#canvas")&&!q("#libBtn")&&q("[role=dialog]"));
ok("original report stays inert and consequence is complete",q("#content").textContent.includes("<script>must remain inert</script>")&&!q("#content script")&&q("#content").textContent.includes("The original consequence remains visible"));
const body=q("#content"),form=q("#decisionForm").getBoundingClientRect(),button=q("button[value=DEFER]").getBoundingClientRect();
ok("long feedback scrolls without hiding decision controls",body.scrollHeight>body.clientHeight&&body.scrollWidth<=body.clientWidth+1&&form.bottom<=innerHeight+1&&button.bottom<=innerHeight&&button.left>=0&&button.right<=innerWidth);
q("#reason").value="User preserves this original suggestion";q("button[value=DEFER]").click();
await wait(()=>q("button[value=DEFER]").disabled);
for(let i=0;i<100;i++){const doc=await request("/api/reviews?runId="+encodeURIComponent(prompt.runId));if(doc.review.actions[0].candidates[0].findings[0].effectiveDecision==="DEFER"){ok("real click settles original finding without claiming revision",!doc.review.actions[0].candidates[0].findings[0].revised);break;}if(i===99)ok("real click reaches original decision",false);await new Promise(r=>setTimeout(r,50));}
}catch(failure){ok("dedicated review exception: "+failure.stack,false);}
const out=document.createElement("pre");out.id="domresult";out.hidden=true;out.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.append(out);
})();`

func TestReviewWindowPendingControlsRemainEnabled(t *testing.T) {
	browser := panelBrowser(t)
	b, f, run := panelReviewFixture(t)
	script, err := ui.ReadFile("ui/review.js")
	if err != nil {
		t.Fatal(err)
	}
	middleware := func(next http.Handler) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /review.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(script)
			w.Write([]byte(`
(async()=>{for(let i=0;i<200&&!prompt;i++)await new Promise(r=>setTimeout(r,50));
document.getElementById("reason").value="我已读完原反馈，准备选择处置";
const buttons=[...document.querySelectorAll("#decisionForm button")],out=document.createElement("pre");out.id="domresult";out.hidden=true;out.textContent="RESULT\n"+(prompt&&buttons.length===4&&buttons.every(b=>!b.disabled)?"PASS pending controls accept a real user choice":"FAIL pending controls disabled")+"\nEND";document.body.append(out);})();`))
		})
		mux.Handle("/", next)
		return mux
	}
	server, _ := startDomServer(t, b, nil, middleware)
	window, _, err := server.openWindowFor("", &ReviewWindow{RunID: run.RunID})
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dir, err := filepath.Abs("../../.gates/tmp/review-confirmation")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dump := cdpDOM(t, browser, window.URL, 1280, 720, filepath.Join(dir, "review-window-pending.png"))
	t.Log(dump)
	domResults(t, dump)
	current, err := f.Show()
	if err != nil || current.Revision != run.Revision {
		t.Fatal("reading feedback settled a decision", err)
	}
}
