package app

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
)

func TestWorkerPromptUsesOriginalExecutionInterface(t *testing.T) {
	for _, test := range []struct{ provider, parent string }{{host.Codex, originalParentSession}, {host.Claude, ""}} {
		t.Run(test.provider, func(t *testing.T) {
			f, session := executionApplication(t, test.provider)
			op := onlyExecution(t, executionAdvance(t, f, session))
			if session.Provider != host.Codex || session.Parent != originalParentSession || op.Parent != test.parent {
				t.Fatal("原执行父身份不符", session.Provider, session.Parent, op.Parent, test.parent)
			}
			var request struct{ Prompt string }
			if err := json.Unmarshal(op.Request, &request); err != nil {
				t.Fatal(err)
			}
			material, err := readWorkerMaterial(op.Material)
			if err != nil {
				t.Fatal(err)
			}
			want := material.Prompt
			if test.parent != "" {
				want = fixturePrompt(t, op, material)
			}
			if request.Prompt != want || strings.Contains(request.Prompt, "operation=input") != (test.parent != "") {
				t.Fatal("执行取得了不可调用的工作者问答入口", test.provider, op.Parent, strings.Contains(request.Prompt, "operation=input"))
			}
			format, err := worker.ResultSchema(material.Input)
			if err != nil {
				t.Fatal(err)
			}
			var published strings.Builder
			encoder := json.NewEncoder(&published)
			encoder.SetEscapeHTML(false)
			if err := encoder.Encode(format); err != nil {
				t.Fatal(err)
			}
			issued, err := os.ReadFile(op.Material.Path)
			if err != nil {
				t.Fatal(err)
			}
			// A child reads its tools in the first prompt. An independent execution has them declared by its host.
			copies := strings.Count(request.Prompt, strings.TrimSpace(published.String()))
			if want := map[bool]int{true: 1}[test.parent != ""]; copies != want {
				t.Fatalf("the first prompt carries the submission format %d times, want %d", copies, want)
			}
			if test.parent == "" && bytes.Contains(op.Request, []byte("additionalProperties")) || bytes.Contains(issued, []byte("additionalProperties")) {
				t.Fatal("the execution request or the issued material repeats a tool format")
			}
		})
	}
}
