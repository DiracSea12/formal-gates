package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestManagedWorkerInputKeepsSiblingAndParentIndependent(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) { testManagedWorkerInputIndependence(t, cancelled) })
	}
}

func testManagedWorkerInputIndependence(t *testing.T, parentCancelled bool) {
	driving := make(chan struct{})
	returnParent := make(chan struct{})
	answers := map[string]chan string{"first": make(chan string), "second": make(chan string)}
	asked := make(chan string, len(answers))
	f := startServeFixture(t, func(ctx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		if name == "drive" {
			close(driving)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-returnParent:
				return "original parent returned", nil
			}
		}
		var input struct {
			Operation string
			Source    struct{ Agent string }
		}
		if name != "worker" || json.Unmarshal(raw, &input) != nil {
			return nil, fmt.Errorf("unexpected native call %s", name)
		}
		if err := confirm(&Form{Message: "question-" + input.Source.Agent}); err == nil {
			return nil, fmt.Errorf("child connection opened a form")
		}
		if input.Operation != "input" {
			return "completed-" + input.Source.Agent, nil
		}
		asked <- input.Source.Agent
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case answer := <-answers[input.Source.Agent]:
			return answer, nil
		}
	})
	f.send(`{"id":"parent","method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	<-driving
	child := func(id, operation string) {
		f.send(fmt.Sprintf(`{"id":%q,"method":"tools/call","params":{"name":"worker","arguments":{"operation":%q,"execution":{"runId":"run","task":"work/agent","generation":1,"attemptId":"attempt","executionId":"execution"},"source":{"session":"parent","agent":%q}},"_meta":{"claudecode/toolUseId":%q}}}`, id, operation, id, "call-"+id))
	}
	child("first", "input")
	<-asked
	child("sibling", "workspace")
	testkit.WaitOutput(t, &f.out, `completed-sibling`)
	child("second", "input")
	<-asked
	f.send(`{"id":"ping","method":"ping"}`)
	testkit.WaitOutput(t, &f.out, `"id":"ping",`)
	if parentCancelled {
		f.send(`{"method":"notifications/cancelled","params":{"requestId":"parent"}}`)
	} else {
		close(returnParent)
	}
	testkit.WaitOutput(t, &f.out, `"id":"parent",`)
	answers["second"] <- "answer-second"
	testkit.WaitOutput(t, &f.out, `answer-second`)
	answers["first"] <- "answer-first"
	testkit.WaitOutput(t, &f.out, `answer-first`)
	if strings.Contains(f.out.String(), "elicitation/create") {
		t.Fatal("子职责连接直接打开了表单", f.out.String())
	}
	decoder := json.NewDecoder(strings.NewReader(f.out.String()))
	completed := map[string]bool{}
	for decoder.More() {
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		id, _ := frame["id"].(string)
		if id != "parent" && id != "first" && id != "second" && id != "sibling" {
			continue
		}
		result, ok := frame["result"].(map[string]any)
		if !ok || result["isError"] != (id == "parent" && parentCancelled) {
			t.Fatal("原职责结果被别的调用影响", frame)
		}
		completed[id] = true
	}
	if len(completed) != 4 {
		t.Fatal("原调用未全部收尾", completed)
	}
}
