package harness

import (
	"fmt"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func (t *nativeWorkspaceTools) readMessagePayload(a nativeWorkspaceArguments) (any, error) {
	if t.services.Messages == nil || t.services.Payload == nil {
		return nil, fmt.Errorf("managed payload capability is unavailable; original message text remains readable through message")
	}
	fact, err := t.fact(a.Read, "message")
	if err != nil {
		return nil, err
	}
	ref, messages, err := t.originalMessages()
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		if len(fact.Paths) != 1 || fact.Paths[0] != message.ID {
			continue
		}
		body, err := t.services.Payload(t.directory, ref.Session, message)
		if err != nil {
			return nil, err
		}
		page, lines, err := pageLines(textLines(string(body)), a.From, a.To, pageContentLimit)
		if err != nil {
			return nil, err
		}
		if err := t.confirmMessageRead(ref.Session, message, body); err != nil {
			return nil, err
		}
		return page.describe(map[string]any{"lines": lines, "contentDigest": definition.Digest(body)}), nil
	}
	return nil, fmt.Errorf("payload read differs from this original action, attempt or identity")
}

func (t *nativeWorkspaceTools) supplementaryMessages(session string) ([]workflow.TaskMessage, error) {
	if t.access.Messages != nil {
		return t.access.Messages(session)
	}
	_, messages, err := t.originalMessages()
	return messages, err
}

func (t *nativeWorkspaceTools) readMessage(a nativeWorkspaceArguments) (any, error) {
	if a.Read != 0 && a.Entry != 0 || a.Entry == 0 && (a.From != 0 || a.To != 0) {
		return nil, fmt.Errorf("读原文时填 entry，可加 from、to；确认收到时只填 read")
	}
	if t.services.Messages == nil {
		return nil, fmt.Errorf("original host worker supplementary messages are unavailable")
	}
	ref, messages, err := t.originalMessages()
	if err != nil {
		return nil, err
	}
	if a.Read != 0 {
		fact, err := t.fact(a.Read, "message")
		if err != nil {
			return nil, err
		}
		for _, message := range messages {
			if len(fact.Paths) != 1 || fact.Paths[0] != message.ID {
				continue
			}
			if t.historical(message) {
				return nil, fmt.Errorf("MESSAGE_BINDING: earlier delivery is read-only context, not a new acknowledgement")
			}
			return map[string]any{"delivered": message.Read, "read": a.Read}, nil
		}
		return nil, fmt.Errorf("message read differs from this original action, attempt or identity")
	}
	if a.Entry == 0 {
		return map[string]any{"messages": t.messageEntries(messages)}, nil
	}
	if a.Entry < 1 || a.Entry > len(messages) {
		return nil, fmt.Errorf("select an original message entry")
	}
	message := messages[a.Entry-1]
	page, lines, err := pageLines(textLines(message.Text), a.From, a.To, pageContentLimit)
	if err != nil {
		return nil, err
	}
	claimed, err := t.services.Messages(t.directory, ref.Session, a.Entry)
	if err != nil {
		return nil, err
	}
	if len(claimed) != 1 || claimed[0].ID != message.ID || claimed[0].Text != message.Text {
		return nil, fmt.Errorf("message differs from its original selected entry")
	}
	message = claimed[0]
	if err := t.enterExecutionWindow(); err != nil {
		return nil, err
	}
	if err := t.refreshFacts(); err != nil {
		return nil, err
	}
	number, err := t.publish(nativeToolFact{Kind: "message", Paths: []string{message.ID}})
	if err != nil {
		return nil, err
	}
	if err := t.confirmMessageRead(ref.Session, message, []byte(message.Text)); err != nil {
		return nil, err
	}
	result := map[string]any{"read": number, "lines": lines, "instruction": "Successful content delivery records receipt. A payload reference requires its payload page. Receipt does not assert full reading."}
	if t.historical(message) {
		result["historical"] = true
		result["instruction"] = "This is read-only context from an earlier worker. Its original delivery outcome is shown by status; there is no new delivery acknowledgement."
		result["status"] = message.Status
		if message.Reason != "" {
			result["deliveryReason"] = message.Reason
		}
	}
	return page.describe(result), nil
}

// originalMessages returns the running host worker's original messages. Message
// transactions acquire the same admission window through their engine owner, so
// it leaves that window; workspace facts are published after reacquiring it.
func (t *nativeWorkspaceTools) originalMessages() (host.Invocation, []workflow.TaskMessage, error) {
	if t.services.Messages == nil {
		return host.Invocation{}, nil, fmt.Errorf("original host worker supplementary messages are unavailable")
	}
	var ref host.Invocation
	if t.hostWorker {
		observed, turn, err := hostWorkerInvocation(t.directory, t.services)
		if err != nil {
			return ref, nil, err
		}
		if turn.State != "running" {
			return ref, nil, fmt.Errorf("message requires its original running native child")
		}
		ref = observed
	} else {
		identity, err := runnerStartEvidence(t.provider, t.directory)
		if err != nil {
			return ref, nil, err
		}
		if !NativeJobAlive(t.directory) {
			return ref, nil, fmt.Errorf("message requires its original live runner")
		}
		ref.Session = identity
	}
	t.leaveExecutionWindow()
	messages, err := t.services.Messages(t.directory, ref.Session, 0)
	return ref, messages, err
}

// messageEntries indexes the original messages by entry with a one-line summary.
func (t *nativeWorkspaceTools) messageEntries(messages []workflow.TaskMessage) []map[string]any {
	entries := []map[string]any{}
	for index, message := range messages {
		lines := textLines(message.Text)
		summary := []rune(strings.TrimSpace(strings.SplitN(message.Text, "\n", 2)[0]))
		if len(summary) > 160 {
			summary = append(summary[:160], '…')
		}
		if message.Status == "WITHDRAWN" {
			summary = []rune("Withdrawn by the user; retained in the original message record.")
		}
		entry := map[string]any{"entry": index + 1, "summary": string(summary), "status": message.Status, "lines": len(lines)}
		if t.historical(message) {
			entry["historical"] = true
		}
		entries = append(entries, entry)
	}
	return entries
}

// historical reports whether a message was delivered to an earlier worker:
// it is read-only context for this one, with no new acknowledgement.
func (t *nativeWorkspaceTools) historical(message workflow.TaskMessage) bool {
	return message.Read && message.Execution != t.execution
}

// textLines splits text into lines that keep their line endings.
func textLines(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func (t *nativeWorkspaceTools) confirmMessageRead(identity string, message workflow.TaskMessage, body []byte) error {
	if message.Read {
		return nil
	}
	if t.services.ReadMessage == nil {
		return fmt.Errorf("original message read confirmation capability is unavailable")
	}
	digest := definition.Digest(body)
	t.confirmRead = func() error {
		return t.services.ReadMessage(t.directory, identity, message.ID, digest)
	}
	return nil
}
