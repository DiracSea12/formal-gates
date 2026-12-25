package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// A host gives the model every part of a tool result, so each tool a
// conversation calls answers with text it can act on, and nothing beside it.
func TestConversationToolsAnswerWithReadableTextAlone(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	const session = "11111111-1111-4111-8111-111111111111"
	for _, provider := range []string{"claude", "codex", "dsh"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			target := installConfirmationHost(t, root, provider)
			position := hostPermissionProject(t, root)
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			metadata, source := map[string]any{}, map[string]any{}
			switch provider {
			case "claude":
				claudeHome := filepath.Join(home, ".claude")
				t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
				recordClaudeSession(t, claudeHome, root, session)
				metadata["claudecode/toolUseId"] = "toolu_original"
				source["source"] = map[string]string{"session": session}
			case "codex":
				writeStartControllerRollout(t, filepath.Join(home, ".codex"), host.Call{Session: session, Turn: "original-turn"})
				metadata["x-codex-turn-metadata"] = map[string]string{"thread_id": session, "turn_id": "original-turn"}
			case "dsh":
				transcript := filepath.Join(t.TempDir(), "owner.jsonl")
				mustWriteCLI(t, transcript, `{"sessionId":"`+session+`","event":{"type":"assistant/message","seq":1,"data":{"usage":{"inputTokens":100,"outputTokens":10,"cacheReadTokens":50}}}}`+"\n")
				policy := filepath.Join(filepath.Dir(transcript), "policy.json")
				mustWriteCLI(t, policy, string(mustJSON(t, map[string]any{"session": session, "transcript": transcript, "mode": "danger-full-access", "pid": os.Getpid()})))
				metadata["formal-gates/owner"] = app.OwnerBinding{Session: session, Transcript: transcript, Provider: host.DeepSeek}
				metadata["formal-gates/native-command-source"] = map[string]string{"policy": policy}
			}
			call, closeConnection := serveToolConnection(t, []string{"--root", root, "--package-root", target}, false, nil)
			defer closeConnection()
			for _, step := range []struct {
				tool      string
				arguments map[string]any
				facts     []string
			}{
				{"settings", map[string]any{"operation": "show"}, []string{"配置：仅评审", "流程节点（flow-node）：\n1. 产品审：开", "已保存的配置（configuration）"}},
				{"precheck_intake", nil, []string{"requirements.md"}},
				{"precheck_intake", map[string]any{"document": 1}, []string{"预检通过，已存为受理材料", "REQ-001", "AC-001"}},
				{"select_intake", map[string]any{"intake": position, "configuration": "仅评审"}, []string{"流程："}},
				{"drive", nil, []string{"流程："}},
				{"workflow_next", map[string]any{"run": 1}, []string{"节点（node）", "产品审", "19. 终止流程"}},
				{"workflow_next", map[string]any{"run": 1, "fields": []map[string]string{{"name": "node", "value": "19"}}}, []string{"已准备好候选 1，尚未提交。", "用 confirm_conversation 提交，candidate = 1"}},
				{"confirm_conversation", map[string]any{"run": 1, "candidate": 1}, []string{"流程："}},
			} {
				arguments := map[string]any{"root": root}
				for _, fields := range []map[string]any{step.arguments, source} {
					for name, value := range fields {
						arguments[name] = value
					}
				}
				result := call(step.tool, arguments, metadata)
				text := replyText(t, result)
				t.Logf("%s %v (%d bytes)\n%s", step.tool, step.arguments, len(text), text)
				if _, program := result["structuredContent"]; program || result["isError"] != false || json.Valid([]byte(text)) {
					t.Errorf("%s gave the model something other than readable text: %v", step.tool, result)
				}
				for _, fact := range step.facts {
					if !strings.Contains(text, fact) {
						t.Errorf("%s did not tell %q", step.tool, fact)
					}
				}
				for _, private := range []string{filepath.Join(root, ".gates"), filepath.ToSlash(filepath.Join(root, ".gates")), ".formal-gates", "state.json"} {
					if strings.Contains(text, private) {
						t.Errorf("%s points the model at an internal file: %s", step.tool, private)
					}
				}
			}
		})
	}
}

// The conversation learns what each confirmed batch delivers, covers and where
// it is developed from the reply itself. What a batch does not have is left out.
func TestConfirmedPlanNamesEachBatchAndItsAcceptancePoints(t *testing.T) {
	run := app.Run{RunID: "planned", Status: "ACTIVE", FlowProgress: workflow.FlowProgress{PlanConfirmed: true, PlanSource: "confirmed", DevelopmentBatches: []workflow.DevelopmentBatchProgress{
		{DevelopmentBatch: plan.DevelopmentBatch{ID: "rules", Deliverable: "共用规则", RequirementPoints: []string{"AC-001", "AC-002"}}, Required: true, Status: workflow.TaskTerminal},
		{DevelopmentBatch: plan.DevelopmentBatch{ID: "entry", Deliverable: "命令入口", RequirementPoints: []string{"AC-003"}}, Required: true},
		{DevelopmentBatch: plan.DevelopmentBatch{ID: "tools", Deliverable: "整理工具"}, Required: true},
		{DevelopmentBatch: plan.DevelopmentBatch{ID: "slow", Deliverable: "耗时检查"}, OwnerDisplayName: "slow"},
		{DevelopmentBatch: plan.DevelopmentBatch{ID: "docs", Deliverable: "说明", RequirementPoints: []string{"AC-004"}}, OwnerDisplayName: "docs"},
	}}}
	text := workflowPlanProgressText([]app.Run{run})
	for _, want := range []string{"开发计划（已确认）：", "1. 共用规则（验收条件 AC-001、AC-002）：已完成", "2. 命令入口（验收条件 AC-003）：尚未开始", "3. 整理工具：尚未开始", "4. 耗时检查（工作区 slow）：尚未开始", "5. 说明（验收条件 AC-004；工作区 docs）：尚未开始"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the confirmed plan does not tell %q: %s", want, text)
		}
	}
}

// Only a missing verification or an established problem left unrepaired takes
// the guarantee away; a P3 is listed without doing so.
func TestCompletedRunTellsWhyItIsNotGuaranteed(t *testing.T) {
	unrepaired := workflow.ProblemDisposition{Severity: "P2", Message: "空输入时没有提示", Reason: "用户决定本次不修"}
	suggestion := workflow.ProblemDisposition{Severity: "P3", Message: "帮助文字可以更短", Reason: "不影响使用"}
	missing := "没有做黑盒和白盒验证。用户选择的配置没有启用 QA。"
	for _, scenario := range []struct {
		name string
		run  app.Run
		want string
	}{
		{"guaranteed", app.Run{}, "流程已完成。"},
		{"suggestion only", app.Run{DeferredProblems: []workflow.ProblemDisposition{suggestion}},
			"流程已完成。\n没有采用的建议，不影响保证：\n- " + suggestion.Text()},
		{"verification missing", app.Run{NotGuaranteed: []string{missing}},
			"流程已完成。\n本次交付不作保证，请逐条告诉用户：\n- " + missing},
		{"problem left unrepaired", app.Run{NotGuaranteed: []string{unrepaired.Text()}, DeferredProblems: []workflow.ProblemDisposition{unrepaired, suggestion}},
			"流程已完成。\n本次交付不作保证，请逐条告诉用户：\n- " + unrepaired.Text() + "\n没有采用的建议，不影响保证：\n- " + suggestion.Text()},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			scenario.run.RunID, scenario.run.Status = "finished", "COMPLETE"
			reply := workflowConsumption{Run: scenario.run, Boundary: "COMPLETE"}.conversation(nil, "")
			if got := reply.text(); got != "流程：finished\n"+scenario.want {
				t.Fatalf("completion report = %q", got)
			}
		})
	}
}

// A finished run takes no more decisions, so it offers none.
func TestFinishedRunOffersNoDecisionToChange(t *testing.T) {
	run := app.Run{RunID: "reviewed", Status: "ACTIVE", Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "product-review", Candidates: []app.ReviewCandidateFace{{
		Correctable: true, Findings: []app.ReviewFindingFace{{Severity: "P2", EffectiveDecision: "CONFIRM", Evidence: review.Finding{Title: "失败时没有说明"}}},
	}}}}}}
	const offered = "review = 1，candidate = 1，finding = 1"
	if text := workflowStateText([]app.Run{run}); !strings.Contains(text, offered) {
		t.Fatal("a running run hides the decision the user can change", text)
	}
	run.Status = "COMPLETE"
	if text := workflowStateText([]app.Run{run}); strings.Contains(text, offered) {
		t.Fatal("a finished run offers a decision it refuses", text)
	}
}

// A host script acts on the issued work, never on the run's history.
func TestHostScriptReplyDoesNotGrowWithValidationRounds(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	value, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil || len(value.Operations) != 1 {
		t.Fatal(value.Operations, err)
	}
	size := func(rounds int) int {
		value.Run.Validation = &workflow.Validation{}
		for range rounds {
			value.Run.Validation.Waves = append(value.Run.Validation.Waves, workflow.ValidationWave{Status: "COMPLETE"})
		}
		facts, text := &workflowHostFacts{}, strings.Builder{}
		current := streams
		current.Stdout, current.nativeTool, current.hostFacts = &text, "drive", facts
		if code, err := printCurrentWorkflowConsumption(current, f, value, false, nil); err != nil || code != 0 {
			t.Fatal(code, err)
		}
		if len(facts.Operations) != 1 || facts.Operations[0].Ref != value.Operations[0].Ref || facts.Operations[0].Request.Prompt == "" {
			t.Fatal("the script lost the issued work", facts.Operations)
		}
		return len(mustJSON(t, facts)) + text.Len()
	}
	if first, tenth := size(1), size(10); first != tenth {
		t.Fatalf("the reply grew from %d to %d bytes between the first and the tenth round", first, tenth)
	}
}
