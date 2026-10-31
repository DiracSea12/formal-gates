package harness

import (
	"fmt"
	"strings"

	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/host"
)

func (t *nativeWorkspaceTools) readMessagePayload(a nativeWorkspaceArguments) (any, error) {
	if a != (nativeWorkspaceArguments{Action: "payload", Read: a.Read, From: a.From, To: a.To}) || a.Read < 1 {
		return nil, fmt.Errorf("payload selects an original message read and optional line range")
	}
	if len(t.services) == 0 || t.services[0].Messages == nil || t.services[0].Payload == nil {
		return nil, fmt.Errorf("managed payload capability is unavailable; original message text remains readable through message")
	}
	fact, err := t.fact(a.Read, "message")
	if err != nil {
		return nil, err
	}
	ref, turn, err := hostWorkerInvocation(t.directory)
	if err != nil {
		return nil, err
	}
	if turn.State != "running" {
		return nil, fmt.Errorf("payload requires its original running native child")
	}
	t.leaveExecutionWindow()
	messages, err := t.services[0].Messages(t.directory, ref.Session, 0)
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		if len(fact.Paths) != 1 || fact.Paths[0] != message.ID {
			continue
		}
		body, err := t.services[0].Payload(t.directory, ref.Session, message)
		if err != nil {
			return nil, err
		}
		lines := textLines(string(body))
		from, to, ok := linePage(lines, a.From, a.To)
		// An empty payload reads as its one empty page.
		if !ok && !(len(lines) == 0 && from == 1 && to == 0) {
			return nil, fmt.Errorf("payload line range is outside the original text")
		}
		return map[string]any{"messageRead": a.Read, "from": from, "to": to, "totalLines": len(lines), "lines": lines[from-1 : to], "contentDigest": encoder.Digest(body)}, nil
	}
	return nil, fmt.Errorf("payload read differs from this original action, attempt or identity")
}

// HostWorkerMessageIndex lists the supplementary messages of the original
// claim, read-only, without executing pending business checks or publishing
// a read receipt.
func HostWorkerMessageIndex(directory, session string, services ...ExecutionServices) ([]map[string]any, error) {
	ref, turn, err := hostWorkerInvocation(directory)
	if err != nil {
		return nil, err
	}
	if ref.Session != session || turn.State != "running" {
		return nil, fmt.Errorf("message index requires its original running native child")
	}
	tools, err := newNativeWorkspaceTools(directory, services...)
	if err != nil {
		return nil, err
	}
	_, messages, err := tools.originalMessages()
	if err != nil {
		return nil, err
	}
	return tools.messageEntries(messages), nil
}

func (t *nativeWorkspaceTools) readMessage(a nativeWorkspaceArguments) (any, error) {
	if a != (nativeWorkspaceArguments{Action: "message", Entry: a.Entry, Read: a.Read, From: a.From, To: a.To}) || a.Read != 0 && (a.Entry != 0 || a.From != 0 || a.To != 0) || a.Entry == 0 && (a.From != 0 || a.To != 0) {
		return nil, fmt.Errorf("message selects its original entry/range or a published message read")
	}
	if len(t.services) == 0 || t.services[0].ReceiptMessage == nil {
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
			if message.Status != "SENDING" && message.Status != "ACCEPTED" {
				return nil, fmt.Errorf("original message has no acknowledged delivery in progress")
			}
			message.Status = "ACCEPTED"
			message.Reason = ""
			if err := t.services[0].ReceiptMessage(t.directory, message); err != nil {
				return nil, err
			}
			return map[string]any{"delivered": true, "read": a.Read}, nil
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
	lines := textLines(message.Text)
	from, to, ok := linePage(lines, a.From, a.To)
	if !ok {
		return nil, fmt.Errorf("message line range is outside the original text")
	}
	claimed, err := t.services[0].Messages(t.directory, ref.Session, a.Entry)
	if err != nil {
		return nil, err
	}
	if len(claimed) != 1 || claimed[0].ID != message.ID || claimed[0].Text != message.Text {
		return nil, fmt.Errorf("message differs from its original selected entry")
	}
	if err := t.enterExecutionWindow(); err != nil {
		return nil, err
	}
	if err := t.refreshFacts(); err != nil {
		return nil, err
	}
	number := 0
	for index, fact := range t.facts {
		if fact.Kind == "message" && len(fact.Paths) == 1 && fact.Paths[0] == message.ID {
			number = index + 1
			break
		}
	}
	if number == 0 {
		number, err = t.publish(nativeToolFact{Kind: "message", Paths: []string{message.ID}})
	}
	result := map[string]any{"read": number, "entry": a.Entry, "from": from, "to": to, "totalLines": len(lines), "lines": lines[from-1 : to], "instruction": "Acknowledge this API delivery with workspace action=message and this read number. Read further pages as needed; acknowledgement does not assert full reading."}
	if t.historical(message) {
		result["historical"] = true
		result["instruction"] = "This is read-only context from an earlier worker. Its original delivery outcome is shown by status; there is no new delivery acknowledgement. Read further pages as needed."
		result["status"] = message.Status
		if message.Reason != "" {
			result["deliveryReason"] = message.Reason
		}
	}
	return result, err
}

// originalMessages returns the running host worker's original messages. Message
// transactions acquire the same admission window through their engine owner, so
// it leaves that window; workspace facts are published after reacquiring it.
func (t *nativeWorkspaceTools) originalMessages() (host.Invocation, []protocol.TaskMessage, error) {
	if len(t.services) == 0 || t.services[0].Messages == nil {
		return host.Invocation{}, nil, fmt.Errorf("original host worker supplementary messages are unavailable")
	}
	ref, turn, err := hostWorkerInvocation(t.directory)
	if err != nil {
		return ref, nil, err
	}
	if turn.State != "running" {
		return ref, nil, fmt.Errorf("message requires its original running native child")
	}
	t.leaveExecutionWindow()
	messages, err := t.services[0].Messages(t.directory, ref.Session, 0)
	return ref, messages, err
}

// messageEntries indexes the original messages by entry with a one-line summary.
func (t *nativeWorkspaceTools) messageEntries(messages []protocol.TaskMessage) []map[string]any {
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
func (t *nativeWorkspaceTools) historical(message protocol.TaskMessage) bool {
	return (message.Status == "ACCEPTED" || message.Status == "UNKNOWN" || message.Status == "FAILED") && t.action != "" && message.ActionID != t.action
}

// textLines splits text into lines that keep their line endings.
func textLines(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// linePage resolves a 1-based inclusive page of lines: an omitted start is the
// first line and an omitted end covers up to 120 lines.
func linePage(lines []string, from, to int) (int, int, bool) {
	if from == 0 {
		from = 1
	}
	if to == 0 {
		to = min(from+119, len(lines))
	}
	return from, to, from >= 1 && to >= from && to <= len(lines)
}
