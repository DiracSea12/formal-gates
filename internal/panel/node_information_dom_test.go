package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestPanelDOMEveryGraphNodeOpensOwnInformation(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	for _, width := range []int{1440, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			b, _, _ := gateFixture(t)
			configuration := settings.Configuration{QAModes: []string{"blackbox", "whitebox"}, FlowSelection: &settings.FlowSelection{Disabled: []string{"product-review"}}}
			if _, err := settings.WriteConfiguration(b.Root, b.Home, "project", "查看", configuration, false, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(b.Root, b.Home, "project", "查看", nil); err != nil {
				t.Fatal(err)
			}
			before := readText(t, projectConfigPath(b.Root))
			run := RunSummary{RunID: "node-information", Status: "RUNNING", Configuration: "查看",
				Nodes: []workflow.ExecutionNodeState{
					{Node: "product-review", Enabled: false, Editable: true},
					{Node: "start-readiness", Enabled: true, Completed: true},
					{Node: "development", Enabled: true, Editable: true},
					{Node: "gate", Enabled: true, Running: true},
					{Node: "repair", Enabled: true, Editable: true, Waiting: true, WaitingReason: "等待验证结果"},
					{Node: "judgement", Enabled: true, Editable: true, Waiting: true, WaitingReason: "等待验证结果"},
				},
				Flow: &workflow.FlowProgress{PlanConfirmed: true, DevelopmentBatches: []workflow.DevelopmentBatchProgress{
					{DevelopmentBatch: plan.DevelopmentBatch{ID: "alpha"}, Required: true, Status: workflow.TaskRunning},
					{DevelopmentBatch: plan.DevelopmentBatch{ID: "beta", DependsOn: []string{"alpha"}}, Required: true, Status: workflow.TaskQueued},
				}},
				Slices: []SliceProgress{{ID: "core", RunID: "node-core", Status: "RUNNING", Flow: &workflow.FlowProgress{PlanConfirmed: true, DevelopmentBatches: []workflow.DevelopmentBatchProgress{{DevelopmentBatch: plan.DevelopmentBatch{ID: "member"}, Required: true, Status: workflow.TaskRunning}}}}},
			}
			var writes atomic.Int32
			recordWrites := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && (r.URL.Path == "/api/settings" || r.URL.Path == "/api/gates") {
						writes.Add(1)
					}
					if r.Method == http.MethodPost && r.URL.Path == "/api/configurations" {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						var request configurationRequest
						if err := json.Unmarshal(body, &request); err != nil || request.Operation != "draft-node" {
							writes.Add(1)
						}
					}
					next.ServeHTTP(w, r)
				})
			}
			server, _ := startDomServer(t, b, nil, execselMiddleware(&tupleLog{}), injectStateMiddleware(b, []RunSummary{run}, nil), recordWrites, domProbeMiddleware(t, everyGraphNodeProbe))
			window, err := server.NewWindow(b.Root, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			dump := cdpDOM(t, browser, window.URL, width, 900)
			t.Log(dump)
			domResults(t, dump)
			if writes.Load() != 0 || readText(t, projectConfigPath(b.Root)) != before {
				t.Fatal("viewing or local draft editing published configuration changes", writes.Load())
			}
			if states, err := filepath.Glob(filepath.Join(b.Root, ".gates", "engine", "*", "state.json")); err != nil || len(states) != 0 {
				t.Fatal("viewing created workflow state", states, err)
			}
		})
	}
}

const everyGraphNodeProbe = `
(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(name,value)=>results.push((value?"PASS ":"FAIL ")+name);
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return true;await new Promise(r=>setTimeout(r,30));}return false;};
 const box=key=>[...document.querySelectorAll(".node")].find(node=>node.dataset.key===key);
 const title=()=>q("#insp h3")?.textContent;
 try{
  await wait(()=>box("op-merge")&&box("v-seal"));closeDrawer();
  const original=JSON.stringify(work),keys=graph.nodes.map(node=>node.key);
  ok("all displayed nodes are keyboard controls",keys.length>7&&keys.every(key=>box(key)?.tabIndex===0&&box(key).getAttribute("role")==="button"));
  for(const key of keys){
   const expected=graph.nodes.find(node=>node.key===key),node=box(key);
   node.click();await wait(()=>q("#insp.open")&&title()===expected.label);
   ok("mouse opens exact node "+key,selKey===key&&title()===expected.label);
   const active=box(key);active.focus();
   const event=new KeyboardEvent("keydown",{key:"Enter",bubbles:true,cancelable:true});active.dispatchEvent(event);
   ok("keyboard opens exact node without scrolling "+key,event.defaultPrevented&&document.activeElement===box(key)&&title()===expected.label);
   if(expected.op){
    ok("operation only offers read-only information "+key,!q("#insp input,#insp select,#insp textarea,#insp [data-f]")&&q("#insp").textContent.includes("仅供查看")&&q("#insp").querySelectorAll("button").length===1);
   }
  }
  ok("pure viewing leaves draft untouched",JSON.stringify(work)===original&&!dirty);
  for(const key of ["op-merge","v-seal"]){
   box(key).focus();const event=new KeyboardEvent("keydown",{key:" ",bubbles:true,cancelable:true});box(key).dispatchEvent(event);
   ok("space opens operation "+key,event.defaultPrevented&&selKey===key&&title()===graph.nodes.find(n=>n.key===key).label);
   await poll();ok("poll keeps exact operation "+key,selKey===key&&q("#insp.open")&&title()===graph.nodes.find(n=>n.key===key).label);
   await Promise.all(q("#insp").getAnimations().map(animation=>animation.finished.catch(()=>{})));
   const rect=q("#insp").getBoundingClientRect();ok("inspector remains inside viewport "+key,rect.left>=-1&&rect.right<=innerWidth+1&&rect.bottom<=innerHeight+1);
   q("#insp .iconbtn").click();ok("close clears operation "+key,!q("#insp.open")&&!selKey);
  }
  box("n-product-review").click();await wait(()=>q('#insp [data-f="enabled"]'));
  ok("disabled responsibility is still inspectable",title()==="产品审"&&!q('#insp [data-f="enabled"]').classList.contains("on")&&!q('#insp [data-f="enabled"]').disabled);
  box("n-start-readiness").click();await wait(()=>q('#insp [data-f="enabled"]'));
  ok("completed responsibility remains read-only",title()==="技术审"&&q('#insp [data-f="enabled"]').disabled&&q("#insp").textContent.includes("已经结束"));
  box("n-gate-alpha").click();await wait(()=>q('#insp [data-f="enabled"]'));
  ok("running shared gate remains read-only",title()==="批次 alpha · 质量门"&&q('#insp [data-f="enabled"]').disabled);
  for(const [key,name] of [["v-repair","返修"],["v-judgement","验证取舍"]]){
   box(key).click();await wait(()=>q('#insp.open')&&title()===name&&q('#insp [data-f="provider"]'));
   ok(name+" waits for its sources without a lock",box(key).querySelector(".st").textContent==="等待验证结果"&&box(key).classList.contains("waiting")&&!q('#insp [data-f="provider"]').disabled&&!q("#insp").textContent.includes("已经结束"));
   ok(name+" shows its switch only when it has one",!!q('#insp [data-f="enabled"]')===(key==="v-repair"));
   const current=nodeState(sel),original={...current};
   Object.assign(current,{running:true,editable:false,waiting:false,waitingReason:""});renderNodes();
   ok(name+" shows running work",box(key).querySelector(".st").textContent==="运行中");
   Object.assign(current,{running:false,completed:true});renderNodes();await renderInspector(true);
   ok(name+" locks once its sources ended",box(key).querySelector(".st").textContent==="已完成"&&q("#insp").textContent.includes("已经结束"));
   Object.assign(current,original);await renderInspector(true);
  }
  ok("judgements explain why they have no switch",(box("v-judgement").click(),await wait(()=>title()==="验证取舍"),q("#insp").textContent.includes("随 QA 和质量门启用，没有单独的开关")));
  box("n-dev-alpha").click();await wait(()=>q('#insp [data-f="enabled"]'));
  q('#insp [data-f="enabled"]').click();await finishNodeEdits();
  box("sl-dev-core-member").click();await wait(()=>q('#insp [data-f="enabled"]'));
  ok("different instances keep exact identity and share configuration",title()==="开发分片 core · 批次 member"&&sel==="development"&&q("#insp").textContent.includes("共享「开发」配置")&&!q('#insp [data-f="enabled"]').classList.contains("on")&&[...document.querySelectorAll('.node[data-resp="development"]')].every(node=>node.classList.contains("disabled")));
  const draft=JSON.stringify(work);await poll();
  ok("poll preserves selected instance and unsaved draft",selKey==="sl-dev-core-member"&&title()==="开发分片 core · 批次 member"&&JSON.stringify(work)===draft&&dirty);
  box("v-seal").click();document.dispatchEvent(new KeyboardEvent("keydown",{key:"Escape",bubbles:true}));
  ok("escape closes operation information",!q("#insp.open")&&!selKey);
 }catch(error){ok(error.stack,false);}
 const output=document.createElement("pre");output.id="domresult";output.style.display="none";output.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(output);
})()
`
