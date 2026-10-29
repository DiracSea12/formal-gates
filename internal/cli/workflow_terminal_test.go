package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/harness"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/nyaosorg/go-readline-ny/keys"
)

// The opt-in fixture uses the actual terminal protocol and keyboard reader.
// Its responses concern only these isolated forms, not a formal workflow run.
func TestWorkflowTerminalInputSerializesCompleteChildForms(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires the real current terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("the original input is not a terminal")
	}
	for _, cancelFirst := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		var output bytes.Buffer
		ready := make(chan struct{})
		var once sync.Once
		label := "Terminal child one"
		if cancelFirst {
			label = "Terminal cancellation owner"
		}
		observed := reviewConfirmationWriter(func(body []byte) (int, error) {
			written, err := output.Write(body)
			if bytes.Contains(body, []byte(label)) {
				once.Do(func() { close(ready) })
			}
			return written, err
		})
		streams := IO{Context: ctx, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: io.MultiWriter(os.Stdout, observed), terminal: newWorkflowTerminal(ctx, cancel, os.Stdin)}
		form := func(message, choice string) *harness.Form {
			return &harness.Form{Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
				"choice": map[string]any{"type": "string", "title": "Choice", "enum": []string{choice}, "enumNames": []string{"Original " + choice}},
				"text":   map[string]any{"type": "string", "title": "Text " + choice},
			}, "required": []string{"choice", "text"}}}
		}
		first, second := form(label, "one"), form("Terminal child two", "two")
		if cancelFirst {
			second.Message = "Waiting terminal child must not read"
			fmt.Fprintln(os.Stdout, "\nCancellation fixture: press Enter once at the first Choice prompt.")
		} else {
			fmt.Fprintln(os.Stdout, "\nInput fixture: paste four lines: one / two spaces + exact one + two spaces / two / two spaces + exact two + two spaces.")
		}
		firstDone, secondDone := make(chan error, 1), make(chan error, 1)
		go func() { firstDone <- readTerminalWorkflowForm(streams, first, []string{"choice", "text"}) }()
		<-ready
		go func() { secondDone <- readTerminalWorkflowForm(streams, second, []string{"choice", "text"}) }()
		errFirst, errSecond := <-firstDone, <-secondDone
		cancel()
		if err := streams.terminal.Close(); err != nil {
			t.Fatal(err)
		}
		if cancelFirst {
			if !errors.Is(errFirst, errUserControlCancelled) || !errors.Is(errSecond, context.Canceled) || len(first.Content) != 0 || len(second.Content) != 0 || strings.Contains(output.String(), second.Message) {
				t.Fatal("cancelled keyboard owner allowed another child to prompt, read, or answer", errFirst, errSecond)
			}
			continue
		}
		if errFirst != nil || errSecond != nil {
			t.Fatal(errFirst, errSecond)
		}
		for _, item := range []struct {
			form         *harness.Form
			choice, text string
		}{{first, "one", "  exact one  "}, {second, "two", "  exact two  "}} {
			var answer struct{ Choice, Text string }
			if err := json.Unmarshal(item.form.Content, &answer); err != nil || answer.Choice != item.choice || answer.Text != item.text {
				t.Fatal("terminal input crossed child ownership or changed original text", answer, err)
			}
		}
		if strings.Index(output.String(), second.Message) < strings.Index(output.String(), "Text one") {
			t.Fatal("concurrent child prompts interleaved before a complete original input")
		}
	}
}

func TestWorkflowTerminalCancelledReadRejectsLateAnswer(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires the real current terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("the original input is not a terminal")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	var once sync.Once
	out := reviewConfirmationWriter(func(body []byte) (int, error) {
		n, err := os.Stdout.Write(body)
		if bytes.Contains(body, []byte("Choice")) {
			once.Do(func() { close(ready) })
		}
		return n, err
	})
	streams := IO{Context: ctx, Stdin: os.Stdin, Stderr: out, terminal: newWorkflowTerminal(ctx, cancel, os.Stdin)}
	defer streams.terminal.Close()
	form := harness.Form{Message: "Isolated terminal cancellation", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
		"choice": map[string]any{"type": "string", "title": "Choice", "enum": []string{"approve"}},
	}, "required": []string{"choice"}}}
	done := make(chan error, 1)
	go func() { done <- readTerminalWorkflowForm(streams, &form, []string{"choice"}) }()
	<-ready
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || len(form.Content) != 0 {
			t.Fatalf("cancelled keyboard input formed a late answer: err=%v content=%s", err, form.Content)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("cancelled keyboard input did not release promptly")
	}
}

func TestWorkflowTerminalPreservesEditingKeysAndText(t *testing.T) {
	for _, item := range []struct {
		event uv.KeyPressEvent
		want  string
	}{
		{uv.KeyPressEvent{Code: uv.KeyEnter}, keys.Enter},
		{uv.KeyPressEvent{Code: uv.KeyBackspace}, keys.Backspace},
		{uv.KeyPressEvent{Code: uv.KeyDelete}, keys.Delete},
		{uv.KeyPressEvent{Code: uv.KeyLeft}, keys.Left},
		{uv.KeyPressEvent{Code: uv.KeyRight}, keys.Right},
		{uv.KeyPressEvent{Code: 'c', Mod: uv.ModCtrl}, keys.CtrlC},
		{uv.KeyPressEvent{Code: 'd', Mod: uv.ModCtrl}, keys.CtrlD},
		{uv.KeyPressEvent{Code: '中', Text: "中文😀"}, "中文😀"},
	} {
		keyboard := workflowTerminal{current: context.Background(), pending: []uv.Event{item.event}}
		got, err := keyboard.GetKey()
		if err != nil || got != item.want {
			t.Fatalf("%#v: got %q, want %q: %v", item.event, got, item.want, err)
		}
	}
}

func TestWorkflowTerminalCancelledChildPreservesNextInput(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires the real current terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("original input is not a terminal")
	}
	root, stop := context.WithCancel(context.Background())
	session := newWorkflowTerminal(root, stop, os.Stdin)
	defer func() { stop(); _ = session.Close() }()
	child, cancel := context.WithCancel(root)
	ready := make(chan struct{})
	var once sync.Once
	out := reviewConfirmationWriter(func(body []byte) (int, error) {
		n, err := os.Stdout.Write(body)
		if bytes.Contains(body, []byte("Cancelled child choice")) {
			once.Do(func() { close(ready) })
		}
		return n, err
	})
	streams := IO{Context: child, Stdin: os.Stdin, Stderr: out, terminal: session}
	form := harness.Form{Message: "Child cancels automatically; do not type yet.", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string", "title": "Cancelled child choice", "enum": []string{"approve"}}}, "required": []string{"choice"}}}
	done := make(chan error, 1)
	go func() { done <- readTerminalWorkflowForm(streams, &form, []string{"choice"}) }()
	<-ready
	select {
	case err := <-done:
		t.Fatal("terminal did not remain in its original input wait", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || len(form.Content) != 0 {
			t.Fatal(err, string(form.Content))
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("cancelled child retained the keyboard")
	}
	streams.Context = root
	for _, want := range []string{"  中文😀abc  ", "one", "two"} {
		form := harness.Form{Message: "Next original input: " + want, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string", "title": "Text"}}, "required": []string{"text"}}}
		if err := readTerminalWorkflowForm(streams, &form, []string{"text"}); err != nil {
			t.Fatal(err)
		}
		var answer struct{ Text string }
		if err := json.Unmarshal(form.Content, &answer); err != nil || answer.Text != want {
			t.Fatalf("input lost or changed: %q want %q, %v", answer.Text, want, err)
		}
	}
	stop()
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	root, stop = context.WithCancel(context.Background())
	session = newWorkflowTerminal(root, stop, os.Stdin)
	streams.Context, streams.terminal = root, session
	next := harness.Form{Message: "New terminal owner; type first-next-line.", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string", "title": "Text"}}, "required": []string{"text"}}}
	if err := readTerminalWorkflowForm(streams, &next, []string{"text"}); err != nil {
		t.Fatal(err)
	}
	var answer struct{ Text string }
	if err := json.Unmarshal(next.Content, &answer); err != nil || answer.Text != "first-next-line" {
		t.Fatal("a closed reader stole the next owner's first input", answer.Text, err)
	}
}
