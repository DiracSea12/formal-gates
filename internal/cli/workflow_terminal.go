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
	input     io.Reader
	gate      chan struct{}
	ctx       context.Context
	stop      context.CancelFunc
	source    cancelreader.CancelReader
	state     *term.State
	events    chan uv.Event
	done      chan struct{}
	readError error
	pending   []uv.Event
	current   context.Context
	output    io.Writer
}

func newWorkflowTerminal(ctx context.Context, stop context.CancelFunc, input io.Reader) *workflowTerminal {
	return &workflowTerminal{input: input, gate: make(chan struct{}, 1), ctx: ctx, stop: stop}
}

func (t *workflowTerminal) initialize(output io.Writer) error {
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
		_ = term.Restore(int(f.Fd()), state)
		return err
	}
	t.source, t.state, t.output = source, state, output
	t.events, t.done = make(chan uv.Event), make(chan struct{})
	go func() {
		defer close(t.done)
		t.readError = uv.NewTerminalReader(source, os.Getenv("TERM")).StreamEvents(t.ctx, t.events)
	}()
	go func() {
		select {
		case <-t.ctx.Done():
			source.Cancel()
		case <-t.done:
		}
	}()
	return nil
}

func (t *workflowTerminal) Close() error {
	if t.source == nil {
		return nil
	}
	t.source.Cancel()
	for {
		select {
		case <-t.events:
		case <-t.done:
			return errors.Join(t.source.Close(), term.Restore(int(t.input.(*os.File).Fd()), t.state))
		}
	}
}

func (t *workflowTerminal) IsOpen() bool              { return t.source != nil }
func (t *workflowTerminal) Open(func(int, int)) error { return nil }
func (t *workflowTerminal) Size() (int, int, error)   { return term.GetSize(int(os.Stdout.Fd())) }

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
	if err := session.initialize(streams.Stderr); err != nil {
		<-session.gate
		return nil, nil, err
	}
	return session, func(err error) {
		if errors.Is(err, errUserControlCancelled) {
			session.stop()
		}
		if local {
			session.stop()
			_ = session.Close()
		}
		<-session.gate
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

func readWorkflowTerminalLine(streams IO, reader *workflowTerminal) (string, error) {
	if err := workflowInteractionContextError(streams); err != nil {
		return "", err
	}
	reader.current = streams.Context
	if reader.current == nil {
		reader.current = reader.ctx
	}
	editor := readline.Editor{Tty: workflowTerminalKeyboard{reader}, Writer: reader.output, PromptWriter: func(io.Writer) (int, error) { return 0, nil }}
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
