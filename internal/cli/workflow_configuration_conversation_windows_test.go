//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

func TestConfigurationConversationPublicWindowRequiresExplicitChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	path := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() { _ = feed.Close(); _ = input.Close(); _ = output.Close(); _ = writer.Close() })
	var diagnostics bytes.Buffer
	served := make(chan int, 1)
	go func() {
		code, err := runWorkflowServe([]string{"--root", root}, IO{Context: ctx, Stdin: input, Stdout: writer, Stderr: &diagnostics})
		if err != nil {
			fmt.Fprintln(&diagnostics, err)
		}
		served <- code
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var value map[string]any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	read()
	arguments := map[string]any{"configuration": "parallel", "flowNode": "qa", "enabled": false}
	call := func(id int) {
		send(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": "configure_conversation", "arguments": arguments}})
	}
	call(2)
	preview := read()
	result := preview["result"].(map[string]any)
	content := result["structuredContent"].(map[string]any)
	if preview["method"] != nil || result["isError"] == true || content["status"] != "confirmation_required" {
		t.Fatal("configuration preview opened a window or applied a choice", preview)
	}
	change := content["change"].(map[string]any)
	arguments["digest"] = change["digest"]
	arguments["choice"] = "confirm"
	call(3)
	if refused := read(); refused["method"] != nil || refused["result"].(map[string]any)["isError"] != true {
		t.Fatal("model-supplied confirmation became a user window response", refused)
	}
	delete(arguments, "choice")
	for index, answer := range []map[string]any{
		{"action": "accept", "content": map[string]any{}},
		{"action": "accept", "content": map[string]any{"choice": "cancel"}},
		{"action": "cancel"},
		{"action": "accept", "content": map[string]any{"choice": "confirm", "approval": true}},
		{"action": "accept", "content": map[string]any{"choice": "confirm"}},
	} {
		call(index + 4)
		window := read()
		if window["method"] != "elicitation/create" {
			t.Fatal("configuration did not use the real user form", window)
		}
		params := window["params"].(map[string]any)
		message := params["message"].(string)
		if !strings.Contains(message, "parallel") || !strings.Contains(message, "当前项目") || !strings.Contains(message, "qa-blackbox") || strings.Contains(message, root) || strings.Contains(message, "consumer") {
			t.Fatal("configuration window lacks the concrete scope and affected node", message)
		}
		schema := params["requestedSchema"].(map[string]any)
		property := schema["properties"].(map[string]any)["choice"].(map[string]any)
		if !reflect.DeepEqual(schema["required"], []any{"choice"}) || property["default"] != nil {
			t.Fatal("configuration window has a default approval or no required choice", schema)
		}
		send(map[string]any{"id": window["id"], "result": answer})
		response := read()
		if response["method"] != nil {
			t.Fatal("configuration response opened another native question", response)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if index < 4 && !bytes.Equal(before, after) {
			t.Fatal("an empty, cancelled or invalid user response changed the configuration", answer)
		}
		if index == 4 {
			result, ok := response["result"].(map[string]any)
			if !ok || result["isError"] == true || nativeReplyResult(t, result)["status"] != "applied" || bytes.Equal(before, after) {
				t.Fatal("explicit native confirmation did not apply the original choice", response)
			}
		}
	}
	_ = feed.Close()
	if code := <-served; code != 0 || diagnostics.Len() != 0 {
		t.Fatal("configuration server failed", code, diagnostics.String())
	}
}

func TestConfigurationConversationRequiresOriginalUserForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	beforeValue := func() settings.Configuration {
		t.Helper()
		_, options, err := settings.LoadConfigurations(root, os.Getenv("HOME"))
		if err != nil {
			t.Fatal(err)
		}
		selected, err := settings.SelectConfiguration(options, "parallel")
		if err != nil {
			t.Fatal(err)
		}
		return selected.Configuration
	}
	before := beforeValue()
	no := false
	choice := workflowConfigurationChoice{Root: root, Scope: "project", Configuration: "parallel", FlowNode: "qa", Enabled: &no}
	forms := 0
	streams := IO{Context: context.Background(), nativeForm: func(any) error { forms++; return fmt.Errorf("unexpected form") }}
	preview, err := workflowConfigurationConversation(streams, choice)
	if err != nil || preview["status"] != "confirmation_required" || forms != 0 || !reflect.DeepEqual(before, beforeValue()) {
		t.Fatalf("preview changed settings or opened a form: %+v forms=%d err=%v", preview, forms, err)
	}
	change, ok := preview["change"].(facade.ConfigurationChange)
	if !ok || change.Digest == "" || change.Scope != "project" || len(change.Effects) != 1 || change.Effects[0].RunID == "" {
		t.Fatalf("preview lost its original run binding: %+v", preview)
	}
	choice.Digest = change.Digest
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		if !strings.Contains(form.Message, change.Name) || !strings.Contains(form.Message, "当前项目") || !strings.Contains(form.Message, "qa-blackbox") || strings.Contains(form.Message, change.Source) || strings.Contains(form.Message, change.Effects[0].RunID) {
			return fmt.Errorf("unexpected configuration form: %s", form.Message)
		}
		form.Action, form.Content = "accept", []byte(`{"choice":"cancel"}`)
		return nil
	}
	cancelled, err := workflowConfigurationConversation(streams, choice)
	if err != nil || cancelled["status"] != "cancelled" || forms != 1 || !reflect.DeepEqual(before, beforeValue()) {
		t.Fatalf("cancel changed the original configuration: %+v forms=%d err=%v", cancelled, forms, err)
	}
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", []byte(`{"choice":"confirm"}`)
		return nil
	}
	accepted, err := workflowConfigurationConversation(streams, choice)
	if err != nil || accepted["status"] != "applied" || forms != 2 || beforeValue().QAModeEnabled("blackbox") {
		t.Fatalf("confirmed configuration did not apply exactly once: %+v forms=%d err=%v", accepted, forms, err)
	}
}

func TestConfigurationConversationRejectsStaleForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	no := false
	choice := workflowConfigurationChoice{Root: root, Scope: "project", Configuration: "parallel", FlowNode: "qa", Enabled: &no}
	preview, err := workflowConfigurationConversation(IO{Context: context.Background()}, choice)
	if err != nil {
		t.Fatal(err)
	}
	choice.Digest = preview["change"].(facade.ConfigurationChange).Digest
	streams := IO{Context: context.Background(), nativeForm: func(value any) error {
		if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "parallel", nil, func(c *settings.Configuration) error {
			c.SetQAMode("whitebox", true)
			return nil
		}); err != nil {
			return err
		}
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", []byte(`{"choice":"confirm"}`)
		return nil
	}}
	if _, err := workflowConfigurationConversation(streams, choice); err == nil {
		t.Fatal("a stale confirmation applied the changed configuration")
	}
	_, options, err := settings.LoadConfigurations(root, os.Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	current, err := settings.SelectConfiguration(options, "parallel")
	if err != nil || !current.Configuration.QAModeEnabled("blackbox") {
		t.Fatal("stale confirmation disabled the original selected QA group", err)
	}
}
