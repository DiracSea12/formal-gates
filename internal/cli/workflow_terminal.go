package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/muesli/cancelreader"
	readline "github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"golang.org/x/term"
)

// One drive owns its terminal source. Child interactions serialize whole forms
// and retain queued input while their individual contexts can be cancelled.
type workflowTerminal struct {
	input         io.Reader
	gate          chan struct{}
	ctx           context.Context
	stop          context.CancelFunc
	source        cancelreader.CancelReader
	state         *term.State
	events        chan uv.Event
	done          chan struct{}
	readError     error
	pending       []uv.Event
	current       context.Context
	output        *os.File
	restoreOutput func() error
}

func newWorkflowTerminal(ctx context.Context, stop context.CancelFunc, input io.Reader) *workflowTerminal {
	return &workflowTerminal{input: input, gate: make(chan struct{}, 1), ctx: ctx, stop: stop}
}

func (t *workflowTerminal) initialize(output *os.File) error {
	if t.source != nil {
		return nil
	}
	f := t.input.(*os.File)
	state, err := term.MakeRaw(int(f.Fd()))
	if err != nil {
		return err
	}
	source, err := uv.NewCancelReader(f)
	if err != nil {
		return errors.Join(err, term.Restore(int(f.Fd()), state))
	}
	restore, err := prepareWorkflowTerminalOutput(output)
	if err != nil {
		return errors.Join(err, source.Close(), term.Restore(int(f.Fd()), state))
	}
	t.restoreOutput = restore
	t.source, t.state, t.output = source, state, output
	t.events, t.done = make(chan uv.Event), make(chan struct{})
	go func() {
		defer close(t.done)
		t.readError = uv.NewTerminalReader(source, os.Getenv("TERM")).StreamEvents(t.ctx, t.events)
	}()
	return nil
}

func (t *workflowTerminal) Close() error {
	// The drive can return on cancellation while a child still owns its form.
	// Stop further input and let that editor finish before restoring the console.
	t.stop()
	t.gate <- struct{}{}
	defer func() { <-t.gate }()
	if t.source == nil {
		return nil
	}
	t.source.Cancel()
	for {
		select {
		case <-t.events:
		case <-t.done:
			err := errors.Join(t.source.Close(), term.Restore(int(t.input.(*os.File).Fd()), t.state))
			t.source = nil
			if t.restoreOutput != nil {
				err = errors.Join(err, t.restoreOutput())
			}
			return err
		}
	}
}

func (t *workflowTerminal) IsOpen() bool              { return t.source != nil }
func (t *workflowTerminal) Open(func(int, int)) error { return nil }
func (t *workflowTerminal) Size() (int, int, error)   { return term.GetSize(int(t.output.Fd())) }

// The editor does not own the shared source and must not close it per field.
type workflowTerminalKeyboard struct{ *workflowTerminal }

func (workflowTerminalKeyboard) Close() error { return nil }

func (t *workflowTerminal) GetKey() (string, error) {
	for {
		if err := t.current.Err(); err != nil {
			return "", err
		}
		if len(t.pending) == 0 {
			select {
			case <-t.current.Done():
				return "", t.current.Err()
			case <-t.ctx.Done():
				return "", t.ctx.Err()
			case <-t.done:
				if t.readError != nil {
					return "", t.readError
				}
				return "", io.EOF
			case event := <-t.events:
				t.pending = append(t.pending, event)
			}
		}
		if err := t.current.Err(); err != nil {
			return "", err
		}
		event := t.pending[0]
		t.pending = t.pending[1:]
		switch event := event.(type) {
		case uv.PasteEvent:
			var pasted []uv.Event
			for _, r := range strings.ReplaceAll(event.Content, "\r\n", "\n") {
				if r == '\n' || r == '\r' {
					pasted = append(pasted, uv.KeyPressEvent{Code: uv.KeyEnter})
				} else {
					pasted = append(pasted, uv.KeyPressEvent{Code: r, Text: string(r)})
				}
			}
			t.pending = append(pasted, t.pending...)
		case uv.KeyPressEvent:
			if text := event.Key().Text; text != "" {
				return text, nil
			}
			name := strings.NewReplacer("ctrl+", "C-", "alt+", "M-", "shift+", "SHIFT-").Replace(event.String())
			if name == "esc" {
				name = "escape"
			}
			if name == "tab" {
				return keys.CtrlI, nil
			}
			if name == "SHIFT-tab" {
				return keys.ShiftTab, nil
			}
			if code, ok := keys.NameToCode[keys.NormalizeName(name)]; ok {
				return string(code), nil
			}
		}
	}
}

func workflowTerminalReader(streams IO) (*workflowTerminal, func(error), error) {
	input, err := terminalControlInput(streams)
	if err != nil {
		return nil, nil, err
	}
	session, local := streams.terminal, streams.terminal == nil
	if local {
		ctx := streams.Context
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, stop := context.WithCancel(ctx)
		session = newWorkflowTerminal(ctx, stop, input)
	}
	if streams.terminalHeld {
		return session, func(error) {}, nil
	}
	current := streams.Context
	if current == nil {
		current = context.Background()
	}
	select {
	case <-current.Done():
		return nil, nil, current.Err()
	case <-session.ctx.Done():
		return nil, nil, session.ctx.Err()
	case session.gate <- struct{}{}:
	}
	if err := current.Err(); err != nil {
		<-session.gate
		return nil, nil, err
	}
	if err := session.ctx.Err(); err != nil {
		<-session.gate
		return nil, nil, err
	}
	if err := session.initialize(streams.Stderr.(*os.File)); err != nil {
		if local {
			session.stop()
		}
		<-session.gate
		return nil, nil, err
	}
	return session, func(err error) {
		if errors.Is(err, errUserControlCancelled) {
			session.stop()
		}
		<-session.gate
		if local {
			_ = session.Close()
		}
	}, nil
}

func workflowTerminalInteraction(streams IO) (IO, func(error), error) {
	if streams.terminal == nil || streams.terminalHeld {
		return streams, func(error) {}, nil
	}
	_, finish, err := workflowTerminalReader(streams)
	if err == nil {
		streams.terminalHeld = true
	}
	return streams, finish, err
}

func readWorkflowTerminalLine(streams IO, reader *workflowTerminal, prompt string) (string, error) {
	if err := workflowInteractionContextError(streams); err != nil {
		return "", err
	}
	reader.current = streams.Context
	if reader.current == nil {
		reader.current = reader.ctx
	}
	// Readline measures this prompt to find the first column it can erase.
	editor := readline.Editor{Tty: workflowTerminalKeyboard{reader}, Writer: streams.Stderr, PromptWriter: func(w io.Writer) (int, error) {
		return io.WriteString(w, prompt)
	}}
	line, err := editor.ReadLine(reader.current)
	if cancelled := workflowInteractionContextError(streams); cancelled != nil {
		return "", cancelled
	}
	if err != nil {
		return "", err
	}
	return line + "\n", nil
}

// userTerminal reports whether file is an interactive terminal.
func userTerminal(file *os.File) bool {
	return term.IsTerminal(int(file.Fd()))
}
