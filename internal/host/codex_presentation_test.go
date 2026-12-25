package host

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexDisplayedMessageRequiresCompletedCurrentRootDelivery(t *testing.T) {
	const body = "问题\n实际影响\n处理办法"
	marker := ConfirmationMarker([]map[string]string{{"runId": "current"}}, body)
	message := func(kind, thread, turn, id, phase, delivery, text string) string {
		return codexRecord("event_msg", map[string]any{
			"type": kind, "thread_id": thread, "turn_id": turn, "item": map[string]any{
				"type": "AgentMessage", "id": id, "phase": phase, "delivery": delivery,
				"content": []map[string]string{{"type": "Text", "text": text}},
			},
		})
	}
	complete := func(thread, turn string) string {
		return message("item_completed", thread, turn, "message", "final_answer", "async", body)
	}
	preparation := func(thread, turn, server, status, id, publication string) string {
		content := map[string]any{"boundary": "ASK"}
		if publication != "" {
			sources := []map[string]string{{"confirmationPresentation": publication}}
			content = map[string]any{"boundary": "HOST_FEEDBACK", "feedback": body,
				"feedbackSources":    sources,
				"feedbackDeliveries": []map[string]any{{"confirmationMarker": publication, "feedback": body, "feedbackSources": sources}}}
		}
		return codexRecord("event_msg", map[string]any{
			"type": "item_completed", "thread_id": thread, "turn_id": turn, "item": map[string]any{
				"type": "McpToolCall", "id": id, "server": server, "tool": "confirm_control", "status": status,
				"result": map[string]any{"structuredContent": content},
			},
		})
	}
	prepare := preparation(codexParentID, "current", "formal-gates", "completed", "prepare", marker)
	retry := preparation(codexParentID, "current", "formal-gates", "completed", "retry", marker)
	other := preparation(codexParentID, "current", "formal-gates", "completed", "other", ConfirmationMarker([]map[string]string{{"runId": "other"}}, body))
	unmarked := preparation(codexParentID, "current", "formal-gates", "completed", "ask", "")
	textOnly := codexRecord("event_msg", map[string]any{
		"type": "item_completed", "thread_id": codexParentID, "turn_id": "current", "item": map[string]any{
			"type": "McpToolCall", "id": "preview", "server": "formal-gates", "tool": "select_intake", "status": "completed",
			"result": map[string]any{"content": []map[string]string{{"type": "text", "text": marker + "\n等待展示。\n\n" + body}}},
		},
	})
	original := complete(codexParentID, "current")
	mentioned := strings.Replace(unmarked, `"boundary":"ASK"`, `"boundary":"HOST_FEEDBACK","feedback":"反馈提到了 confirmation: 的用法。"`, 1)
	another := message("item_completed", codexParentID, "current", "another", "final_answer", "async", body)
	prior := codexStarted("first") + preparation(codexParentID, "first", "formal-gates", "completed", "first", marker)
	end := codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "first"})
	for _, scenario := range []struct {
		name, session, parent, prior, log, want string
	}{
		{name: "current native delivery", session: codexParentID, log: prepare + original, want: "message"},
		{name: "text only preparation", session: codexParentID, log: textOnly + original, want: "message"},
		{name: "repeated preparation after delivery", session: codexParentID, log: prepare + original + retry, want: "message"},
		{name: "prepared after", session: codexParentID, log: original + prepare},
		{name: "foreign preparation", session: codexParentID, log: preparation(codexParentID, "current", "other-server", "completed", "foreign", marker) + original},
		{name: "failed preparation", session: codexParentID, log: preparation(codexParentID, "current", "formal-gates", "failed", "failed", marker) + original},
		{name: "uncommitted record", session: codexParentID, log: prepare + original[:len(original)/2]},
		{name: "another turn", session: codexParentID, log: prepare + complete(codexParentID, "other-turn")},
		{name: "another thread", session: codexParentID, log: prepare + complete(codexChildID, "current")},
		{name: "native child", session: codexChildID, parent: codexParentID, log: preparation(codexChildID, "current", "formal-gates", "completed", "child", marker) + complete(codexChildID, "current")},
		{name: "started only", session: codexParentID, log: prepare + message("item_started", codexParentID, "current", "message", "final_answer", "async", body)},
		{name: "progress message", session: codexParentID, log: prepare + message("item_completed", codexParentID, "current", "message", "commentary", "async", body)},
		{name: "background completion", session: codexParentID, log: prepare + message("item_completed", codexParentID, "current", "message", "final_answer", "", body)},
		{name: "incomplete body", session: codexParentID, log: prepare + message("item_completed", codexParentID, "current", "message", "final_answer", "async", "问题")},
		{name: "superseded turn", session: codexParentID, log: prepare + original + codexStarted("newer")},
		{name: "same body after a different publication", session: codexParentID, log: prepare + other + original},
		{name: "unmarked result before display", session: codexParentID, log: prepare + unmarked + original, want: "message"},
		{name: "ordinary feedback mentioning the marker prefix", session: codexParentID, log: prepare + mentioned + original, want: "message"},
		{name: "text only feedback mentioning the marker prefix", session: codexParentID, log: prepare + strings.Replace(textOnly, marker, "feedback confirmation:", 1) + original, want: "message"},
		{name: "two complete pairs before reconnect", session: codexParentID, prior: prior + complete(codexParentID, "first") + end, log: other + another, want: "message"},
		{name: "body only on reconnect", session: codexParentID, prior: prior + end, log: original},
		{name: "resumed current native chat", session: codexParentID, prior: prior + complete(codexParentID, "first") + end, want: "message"},
		{name: "retry without display on reconnect", session: codexParentID, prior: prior + complete(codexParentID, "first") + end, log: retry, want: "message"},
		{name: "nearby large record", session: codexParentID, log: prepare + codexRecord("other", strings.Repeat("字", 40_000)) + original, want: "message"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			directory := filepath.Join(home, "sessions", "2026", "11", "27")
			writeCodexRollout(t, directory, scenario.session+"_"+codexChildID,
				codexIdentity(scenario.session, scenario.parent)+scenario.prior+codexStarted("current")+scenario.log)
			id, err := readCodexDisplayedMessage(Call{Session: scenario.session, Turn: "current"}, home, marker,
				func(text string) bool { return text == body })
			if err != nil || id != scenario.want {
				t.Fatalf("message ID %q, want %q, error %v", id, scenario.want, err)
			}
		})
	}
}

func TestCodexWorkerFeedbackPublishesTheOriginalRunsConfirmation(t *testing.T) {
	const body = "发生了什么\n开发计划差异\n这次怎么改\n采用这项差异"
	marker := ConfirmationMarker([]map[string]string{{"runId": "run-original"}}, body)
	other := ConfirmationMarker([]map[string]string{{"runId": "another-run"}}, body)
	entry := func(item map[string]any) string {
		return codexRecord("event_msg", map[string]any{
			"type": "item_completed", "thread_id": codexParentID, "turn_id": "current", "item": item,
		})
	}
	display := entry(map[string]any{
		"type": "AgentMessage", "id": "displayed", "phase": "final_answer", "delivery": "async",
		"content": []map[string]string{{"type": "Text", "text": body}},
	})
	publish := func(id, operation string, observeOnly bool, view map[string]any) string {
		arguments := map[string]any{"operation": operation, "observeOnly": observeOnly}
		if operation == "operations" {
			arguments["parent"] = codexParentID
		} else {
			arguments["runId"] = "run-original"
		}
		return entry(map[string]any{
			"type": "McpToolCall", "id": id, "server": "formal-gates", "tool": "worker", "status": "completed",
			"arguments": arguments,
			"result":    map[string]any{"structuredContent": view},
		})
	}
	delivery := func(owner, publication, text string) map[string]any {
		return map[string]any{"feedback": text, "confirmationMarker": publication, "resumeRunId": owner,
			"feedbackSources": []map[string]string{{"runId": owner, "confirmationPresentation": publication}}}
	}
	feedback := func(item map[string]any) map[string]any {
		return map[string]any{"run": map[string]any{"runId": item["resumeRunId"]}, "boundary": "HOST_FEEDBACK",
			"feedback": item["feedback"], "feedbackSources": item["feedbackSources"]}
	}
	observation := func(item map[string]any) map[string]any {
		view := feedback(item)
		view["feedbackDeliveries"] = []map[string]any{item}
		view["nativeContinuation"] = map[string]bool{"returnToCaller": true}
		return view
	}
	original := delivery("run-original", marker, body)
	earlier := publish("earlier", "observe", false, observation(original))
	batch := func(id, publication string) string {
		foreign := delivery("another-run", ConfirmationMarker(nil, "另一个运行"), "另一个运行")
		selected := delivery("run-original", publication, body)
		value := map[string]any{
			"runs":               map[string]any{"another-run": feedback(foreign), "run-original": feedback(selected)},
			"feedbackDeliveries": []map[string]any{foreign, selected},
			"nativeContinuation": map[string]bool{"returnToCaller": true},
		}
		return publish(id, "operations", false, value)
	}
	child := delivery("child-a", other, "另一段正文")
	second := delivery("child-b", marker, body)
	siblings := map[string]any{"run": map[string]string{"runId": "run-original"}, "boundary": "BLOCKED",
		"children":           map[string]any{"child-a": feedback(child), "child-b": feedback(second)},
		"feedbackDeliveries": []map[string]any{child, second}, "nativeContinuation": map[string]bool{"returnToCaller": true}}
	child["resumeRunId"] = "run-original"
	delete(second, "resumeRunId")
	for _, scenario := range []struct {
		name, log, want string
	}{
		{name: "parent observation", log: earlier, want: "displayed"},
		{name: "batch publishes independently for each run", log: batch("current", marker), want: "displayed"},
		{name: "later batch owns the visible message", log: earlier + batch("nearer", other)},
		{name: "child semantic operation", log: publish("read", "workspace", false, observation(original))},
		{name: "observation only", log: publish("watch", "observe", true, observation(original))},
		{name: "observation also carries a send failure", log: publish("status", "observe", false,
			observation(delivery("run-original", marker, body+"\nNATIVE_ANSWER_SEND_FAILED: previous request"))), want: "displayed"},
		{name: "another run", log: publish("foreign", "observe", false, observation(delivery("another-run", marker, body)))},
		{name: "marker outside sources", log: publish("reply", "observe", false, map[string]any{
			"boundary": "HOST_FEEDBACK", "feedback": body, "feedbackProblem": marker,
		})},
		{name: "child owns the same body", log: earlier + publish("child", "observe", false, observation(delivery("run-original", other, body)))},
		{name: "observation resumes only the first child", log: publish("children", "observe", false, siblings)},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			directory := filepath.Join(home, "sessions", "2026", "11", "27")
			writeCodexRollout(t, directory, codexParentID, codexIdentity(codexParentID, "")+codexStarted("current")+scenario.log+display)
			got, err := readCodexDisplayedMessage(Call{Session: codexParentID, Turn: "current"}, home,
				marker,
				func(displayed string) bool { return displayed == body })
			if err != nil || got != scenario.want {
				t.Fatalf("displayed message %q, want %q, error %v", got, scenario.want, err)
			}
		})
	}
}
