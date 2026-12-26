package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// confirmedOperation is an operation the host confirms from its message alone.
type confirmedOperation interface{ ConfirmationMessage() string }

type contextualConfirmation struct {
	context context.Context
	value   any
}

// ConfirmationWithContext keeps the original requesting connection and value,
// while limiting its native wait to the current consumer's lifetime.
func ConfirmationWithContext(ctx context.Context, confirm func(any) error) func(any) error {
	return func(value any) error {
		if form, ok := value.(*Form); ok {
			form.waitContext = ctx
			return confirm(form)
		}
		return confirm(contextualConfirmation{context: ctx, value: value})
	}
}

const busyConfirmation = "a native confirmation is pending in the host; answer or cancel it there, then retry this request"

// nativeConfirmationPending requires confirmMu to be held.
func (s *server) nativeConfirmationPending() bool {
	if len(s.pendingConfirm) != 0 {
		return true
	}
	for _, call := range s.pendingOutbound {
		if call.method == nativeControlMethod {
			return true
		}
	}
	return false
}

// waitConfirmation serializes forms and native controls within their original scope.
func (s *server) waitConfirmation(ctx context.Context, invocation *ToolCall) error {
	for {
		s.confirmMu.Lock()
		var pending <-chan struct{}
		for _, current := range s.calls() {
			if current.confirming != nil && current.scope == invocation.scope {
				pending = current.confirming
				break
			}
		}
		if pending == nil {
			invocation.confirming = make(chan struct{})
			s.confirmMu.Unlock()
			return nil
		}
		s.confirmMu.Unlock()
		select {
		case <-pending:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// releaseConfirmation requires confirmMu to be held.
func (s *server) releaseConfirmation(invocation *ToolCall) {
	close(invocation.confirming)
	invocation.confirming = nil
}

// confirmAnswer classifies one routed elicitation reply.
func (s *server) confirmAnswer(response inboundFrame, form *Form) error {
	if response.Method == "notifications/cancelled" {
		if form != nil {
			form.Action, form.HostAction = "cancel", "cancel"
		}
		return FormActionError("cancel")
	}
	if len(response.Error) != 0 {
		var message string
		if json.Unmarshal(response.Error, &message) != nil {
			message = string(response.Error)
		}
		if form != nil {
			return &FormUnanswered{Reason: message}
		}
		return fmt.Errorf("native confirmation failed: %s", message)
	}
	var result struct {
		Action  string          `json:"action"`
		Content json.RawMessage `json:"content"`
	}
	err := json.Unmarshal(response.Result, &result)
	if err != nil || result.Action != "accept" && result.Action != "decline" && result.Action != "cancel" {
		if form != nil {
			return &FormUnanswered{}
		}
		return fmt.Errorf("native confirmation has no supported host action")
	}
	if form != nil {
		// Codex uses the same empty decline when it cannot present the form and
		// when the client declines. Neither supplies a business decision, and
		// neither does an acceptance without the form's fields.
		var fields map[string]json.RawMessage
		empty := json.Unmarshal(result.Content, &fields) != nil || fields == nil
		if empty && (result.Action == "accept" || s.codexClient && result.Action == "decline") {
			return &FormUnanswered{}
		}
	}
	action := result.Action
	if form != nil {
		form.HostAction = result.Action
		choiceText := s.extendedFormSupported && form.hasChoiceText()
		standard := !choiceText && (form.IsConfirmation() || form.hasChoiceText())
		if choiceText || standard {
			form.RawContent = result.Content
			form.Action = result.Action
			var err error
			if choiceText {
				err = form.decodeQuestions()
			} else {
				err = form.decodeStandard()
			}
			if err != nil && result.Action == "accept" {
				if form.IsConfirmation() {
					form.Action = ""
				}
				return err
			}
			action = form.Action
		} else if result.Action == "accept" {
			form.RawContent, form.Content, form.Action = result.Content, result.Content, result.Action
		} else {
			form.Action = result.Action
		}
		if action != "accept" {
			form.UnacceptedContent = form.Content
			if len(form.UnacceptedContent) == 0 {
				form.UnacceptedContent = result.Content
			}
			form.Content = nil
		}
	}
	if action != "accept" {
		return FormActionError(action)
	}
	return nil
}

// retainUnaccepted keeps what the user entered in a form whose answer no
// longer counts.
func (s *server) retainUnaccepted(response inboundFrame, form *Form) {
	if form == nil {
		return
	}
	original := Form{page: form.page, Questions: form.Questions, RequestedSchema: form.RequestedSchema}
	_ = s.confirmAnswer(response, &original)
	form.RawContent = original.RawContent
	form.Action = original.Action
	form.HostAction = original.HostAction
	form.UnacceptedContent = original.Content
	if len(form.UnacceptedContent) == 0 {
		form.UnacceptedContent = original.UnacceptedContent
	}
}

func (s *server) confirmOnConnection(ctx context.Context, scope string, value any) error {
	formCtx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(context.Canceled)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer stop()
	owner := &ToolCall{cancel: cancel, scope: scope, earlyReplies: map[string]inboundFrame{}}
	s.confirmMu.Lock()
	s.connectionForms[owner] = struct{}{}
	s.confirmMu.Unlock()
	defer func() {
		s.confirmMu.Lock()
		delete(s.connectionForms, owner)
		s.confirmMu.Unlock()
	}()
	return s.confirmation(context.WithValue(formCtx, ToolCallKey{}, owner))(value)
}

func (s *server) supportsConfirmation(structured bool) bool {
	return s.formSupported || structured && s.extendedFormSupported
}

// confirmation asks the host to confirm an operation, or to fill a form, for
// the tool call running under callCtx.
func (s *server) confirmation(callCtx context.Context) func(any) error {
	invocation, _ := callCtx.Value(ToolCallKey{}).(*ToolCall)
	return func(value any) error {
		confirmationCtx := callCtx
		if scoped, ok := value.(contextualConfirmation); ok {
			value = scoped.value
			if scoped.context != nil {
				confirmationCtx = scoped.context
			}
		}
		form, structured := value.(*Form)
		if structured {
			if form == nil {
				return fmt.Errorf("native form is missing its request")
			}
			form.Content = nil
			form.Action = ""
			form.HostAction = ""
			form.UnacceptedContent = nil
			form.RawContent = nil
			form.RequestID = ""
			if form.waitContext != nil {
				confirmationCtx = form.waitContext
			}
		}
		if !s.supportsConfirmation(structured) {
			return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: the current host does not support MCP form elicitation")
		}
		if err := s.waitConfirmation(confirmationCtx, invocation); err != nil {
			return err
		}
		defer func() {
			s.confirmMu.Lock()
			s.releaseConfirmation(invocation)
			s.confirmMu.Unlock()
		}()
		if structured && s.pagedForms && !(s.extendedFormSupported && form.singleQuestion()) {
			return form.askPages(func(page *Form) error { return s.elicit(confirmationCtx, invocation, page) })
		}
		return s.elicit(confirmationCtx, invocation, value)
	}
}

// elicit sends the host one form request and reads its reply. The caller holds
// the confirmation slot of invocation.
func (s *server) elicit(confirmationCtx context.Context, invocation *ToolCall, value any) error {
	form, structured := value.(*Form)
	method := "elicitation/create"
	message := ""
	schema := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	if structured {
		message, schema = form.Message, form.RequestedSchema
		// The extension groups a choice with its text; a form without a
		// choice uses it only when the host lacks the standard form.
		if s.extendedFormSupported && form.hasChoiceText() {
			var err error
			schema, err = form.questionsSchema()
			if err != nil {
				return err
			}
			method = "openai/elicitation/create"
		} else if !s.formSupported {
			method = "openai/elicitation/create"
		} else {
			var err error
			schema, err = form.StandardSchema()
			if err != nil {
				return err
			}
			if title, _ := form.RequestedSchema["title"].(string); title != "" {
				message = title + "\n\n" + message
			}
		}
	} else {
		message = value.(confirmedOperation).ConfirmationMessage()
	}
	waiter := make(chan inboundFrame, 1)
	sent, resolved := false, false
	s.confirmMu.Lock()
	id := confirmationIDPrefix + strconv.Itoa(int(s.confirmationID.Add(1)))
	defer func() {
		s.confirmMu.Lock()
		delete(s.pendingConfirm, id)
		s.confirmMu.Unlock()
		if sent && !resolved {
			_ = s.encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
		}
	}()
	// Resolve a buffered response before exposing this waiter to EOF.
	if early, ok := invocation.earlyReplies[id]; ok {
		delete(invocation.earlyReplies, id)
		waiter <- early
	} else if invocation.foreignReply {
		s.confirmMu.Unlock()
		return errors.New("native confirmation response belongs to another request")
	} else if s.transportEOF {
		s.confirmMu.Unlock()
		return errors.New("native confirmation was not received: transport closed")
	} else {
		s.pendingConfirm[id] = waiter
	}
	// The host is deciding; anything queued behind this call can never
	// run before it finishes, so queued callers get the busy refusal up
	// front.
	flush := s.queued
	s.queued = nil
	s.confirmMu.Unlock()
	for _, queuedFrame := range flush {
		if err := s.encodeBusy(queuedFrame.ID, busyConfirmation); err != nil {
			fmt.Fprintln(s.errout, err)
		}
	}
	if err := s.encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{
		"mode": "form", "message": message,
		"requestedSchema": schema,
	}}); err != nil {
		return err
	}
	if form != nil {
		form.RequestID = id
	}
	sent = true
	response, received, err := s.waitHostReply(confirmationCtx, waiter)
	resolved = received
	if err != nil {
		if received {
			s.retainUnaccepted(response, form)
		}
		return fmt.Errorf("native confirmation cancelled; operation was not executed")
	}
	return s.confirmAnswer(response, form)
}
