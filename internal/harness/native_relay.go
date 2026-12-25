package harness

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"formal-gates/internal/coordination"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

// TerminalConfirmationSource identifies an admitted, directly attached CLI.
const TerminalConfirmationSource = "terminal"

// ErrNativeFormDismissed reports a business form kept pending by the user.
var ErrNativeFormDismissed = fmt.Errorf("original form dismissed: %w", formActionError("cancel"))

// ErrHostPermissionRejected reports the host's explicit rejection of this
// permission request, by the user or the host's own policy. Adapters may
// wrap it, but must not map cancellation, timeout, disconnection, a missing
// channel, abort or validation failure to it.
var ErrHostPermissionRejected = errors.New("host rejected the permission request")

// RelayNativeInteractions delivers responses from the requesting host directly
// to the original native jobs. A written answer still awaits job consumption.
func RelayNativeInteractions(run, confirmationSource string, permission, nativeForm func(any) error, nativeOperation func(NativeAnswerCandidate) (NativeAnswerReceipt, error), parent ...host.Call) (bool, error) {
	questions, err := scanNativeQuestions(run, false)
	if err != nil {
		return false, err
	}
	var caller host.Call
	if len(parent) > 0 {
		caller = parent[0]
	}
	changed := false
	var dismissal error
	terminalPermission := confirmationSource == TerminalConfirmationSource && permission == nil && nativeOperation == nil && nativeForm != nil
	for _, held := range questions {
		projection, err := readNativeInteractionProjection(held.Directory, held.Record)
		if err != nil {
			return changed, err
		}
		if !projection.answerableBy(caller) {
			continue
		}
		if !projection.permission || terminalPermission {
			answered, err := held.relayForm(projection, confirmationSource, nativeForm)
			changed = changed || answered
			if errors.Is(err, ErrNativeFormDismissed) {
				dismissal = err
				continue
			}
			if err != nil {
				return changed, err
			}
			continue
		}
		if active, err := held.currentAndActive(); err != nil {
			return changed, err
		} else if !active {
			continue
		}
		if err := held.relayPermission(projection, confirmationSource, permission, nativeOperation); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, dismissal
}

func nativeExecutionBelongsToRun(run, directory string) (bool, error) {
	relative, err := filepath.Rel(resolveNativePath(run), resolveNativePath(directory))
	return proofcodec.IsNativeExecutionDirectory(relative), err
}

// ReopenNativeForm lets the consumer present the dismissed request again.
func ReopenNativeForm(material string, parent host.Call) error {
	material = resolveNativePath(material)
	directory := proofcodec.NativeInputExecutionDirectory(material)
	records, err := readNativePendings(directory)
	if err != nil {
		return err
	}
	for _, raw := range records {
		record := objectOrEmpty(raw)
		path, err := proofcodec.NativeInputPayloadDirectory(directory, record)
		if err != nil {
			return err
		}
		if path == material {
			held := nativeHeldQuestion{directory, record}
			return held.reopenForm(material, parent)
		}
	}
	return fmt.Errorf("select the original current native form material")
}

func (held nativeHeldQuestion) reopenForm(material string, parent host.Call) error {
	unlock, err := lockFormPresentation(material)
	if err != nil {
		return err
	}
	defer unlock()
	if active, err := held.currentAndActive(); err != nil {
		return err
	} else if !active {
		return fmt.Errorf("select the original current native form material")
	}
	projection, err := readNativeInteractionProjection(held.Directory, held.Record)
	if err != nil {
		return err
	}
	if projection.permission || !projection.answerableBy(parent) {
		return fmt.Errorf("select a dismissed original form from its requesting host")
	}
	dismissed, _, err := held.formStatus(projection)
	if err != nil {
		return err
	}
	if !dismissed {
		return fmt.Errorf("select a dismissed original native form")
	}
	return held.recordFormStatus(reopenedNativeForm)
}

// answerableBy reports whether caller can present this request. A worker's
// question goes to whichever main conversation is advancing its run, and
// never to a child conversation.
func (p nativeInteractionProjection) answerableBy(caller host.Call) bool {
	return p.workerForm == nil || caller.Session != "" && caller.Agent == "" && caller.Parent == ""
}

func lockFormPresentation(material string) (func(), error) {
	// The form owns only its presentation. Other requests and the sender
	// can still read or update the original pending and answer records.
	return coordination.AcquirePath(filepath.Join(material, "presentation.lock"), "native form presentation")
}

func (held nativeHeldQuestion) relayForm(projection nativeInteractionProjection, source string, nativeForm func(any) error) (bool, error) {
	material, err := proofcodec.NativeInputPayloadDirectory(held.Directory, held.Record)
	if err != nil {
		return false, err
	}
	unlock, err := lockFormPresentation(material)
	if err != nil {
		var busy *coordination.LockHeldError
		if errors.As(err, &busy) {
			return false, nil
		}
		return false, err
	}
	defer unlock()
	if active, err := held.currentAndActive(); err != nil || !active {
		return false, err
	}
	dismissed, reopenCount, err := held.formStatus(projection)
	if err != nil || dismissed {
		return false, err
	}
	if nativeForm == nil {
		return false, fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: original native question remains pending")
	}
	if projection.permission {
		projection.operation = nativePermissionOperation(held.Directory, held.Record, projection.operation)
	}
	var form *Form
	selection, err := readNativeInteraction(held.Record, projection, func(value any) error {
		form = value.(*Form)
		form.RequestMaterial = material
		form.ReopenCount = reopenCount
		return nativeForm(form)
	})
	if err != nil {
		var action formActionError
		if !errors.As(err, &action) {
			return false, err
		}
		if action == "cancel" {
			if projection.permission {
				return false, err
			}
			if err := held.recordFormStatus(dismissedNativeForm); err != nil {
				return false, err
			}
			return false, ErrNativeFormDismissed
		}
		selection, err = nativeFormActionSelection(held.Record, projection, string(action))
		if err != nil {
			return false, err
		}
	}
	candidate, err := prepareNativeAnswer(held, projection, selection)
	if err != nil {
		return false, err
	}
	if err := held.submitRelayedAnswer(candidate, source); err != nil {
		return false, err
	}
	if !projection.permission && form.OnAnswerQueued != nil {
		return true, form.OnAnswerQueued()
	}
	return true, nil
}

const (
	dismissedNativeForm = "form-dismissed"
	reopenedNativeForm  = "form-reopened"
)

func (held nativeHeldQuestion) recordFormStatus(status string) error {
	return appendNativeInteraction(held.Directory, map[string]any{
		"request_id": held.Record["request_id"], "connection": held.Record["connection"],
		"method": held.Record["method"], "status": status,
	})
}

func (held nativeHeldQuestion) formStatus(projection nativeInteractionProjection) (dismissed bool, reopenCount int, err error) {
	if projection.permission {
		return false, 0, nil
	}
	records, err := nativeInteractionStatus(held.Directory)
	if err != nil {
		return false, 0, err
	}
	for _, entry := range records {
		if getOf(entry, "method") != held.Record["method"] ||
			!proofcodec.ValuesEqual(getOf(entry, "request_id"), held.Record["request_id"]) ||
			!proofcodec.ValuesEqual(getOf(entry, "connection"), held.Record["connection"]) {
			continue
		}
		switch getOf(entry, "status") {
		case dismissedNativeForm:
			dismissed = true
		case reopenedNativeForm:
			dismissed = false
			reopenCount++
		}
	}
	return dismissed, reopenCount, nil
}

// originalForm returns the form relayForm presents, without presenting it.
func (held nativeHeldQuestion) originalForm(projection nativeInteractionProjection) (*Form, error) {
	var form *Form
	_, err := readNativeInteraction(held.Record, projection, func(value any) error {
		form = value.(*Form)
		return ErrNativeFormDismissed
	})
	if form == nil {
		return nil, err
	}
	return form, nil
}

// DismissedNativeForms returns each unanswered question the user closed, with
// its original material and the display that was closed.
func DismissedNativeForms(run string) ([]*Form, error) {
	questions, err := nativeRunQuestions(run)
	if err != nil {
		return nil, err
	}
	var forms []*Form
	for _, question := range questions {
		projection, err := readNativeInteractionProjection(question.Directory, question.Record)
		if err != nil {
			return nil, err
		}
		dismissed, count, err := question.formStatus(projection)
		if err != nil {
			return nil, err
		}
		if !dismissed {
			continue
		}
		material, err := proofcodec.NativeInputPayloadDirectory(question.Directory, question.Record)
		if err != nil {
			return nil, err
		}
		form, err := question.originalForm(projection)
		if err != nil {
			return nil, err
		}
		form.RequestMaterial, form.ReopenCount = material, count
		forms = append(forms, form)
	}
	return forms, nil
}

func (held nativeHeldQuestion) submitRelayedAnswer(candidate NativeAnswerCandidate, source string) error {
	if active, err := held.active(); err != nil {
		return err
	} else if !active {
		return fmt.Errorf("native invocation stopped while awaiting its host response; the original answer remains unsubmitted")
	}
	return submitNativeAnswer(candidate, source)
}

func (held nativeHeldQuestion) currentAndActive() (bool, error) {
	if current, err := nativeQuestionCurrent(held); err != nil || !current {
		return false, err
	}
	return held.active()
}

func (held nativeHeldQuestion) active() (bool, error) {
	if held.Record["method"] != hostWorkerFormMethod {
		return nativeRelayJobActive(held.Directory)
	}
	owner, err := readHostWorkerFormOwner(held.Record)
	if err != nil {
		return false, err
	}
	return owner.running(), nil
}

// NativeAnswerFailures reads retained sender diagnostics without changing which
// requests or workflow decisions may continue.
func NativeAnswerFailures(run string) error {
	files, err := proofcodec.NativePendingFiles(run)
	if err != nil {
		return err
	}
	var failures []error
	for _, path := range files {
		directory := filepath.Dir(path)
		records, err := readNativePendings(directory)
		if err != nil {
			return err
		}
		for _, raw := range records {
			record := objectOrEmpty(raw)
			if record["status"] != "delivered" {
				failures = append(failures, nativeAnswerSendFailure(directory, record, ""))
			}
		}
	}
	return errors.Join(failures...)
}

func nativeRelayJobActive(directory string) (bool, error) {
	if !NativeJobAlive(directory) {
		return false, nil
	}
	_, err := os.Stat(filepath.Join(directory, "exit.json"))
	if err == nil {
		return false, nil
	}
	if os.IsNotExist(err) {
		return true, nil
	}
	return false, err
}

func (held nativeHeldQuestion) relayPermission(projection nativeInteractionProjection, source string, permission func(any) error, nativeOperation func(NativeAnswerCandidate) (NativeAnswerReceipt, error)) error {
	prepare := func(choice int, kind string) (NativeAnswerCandidate, error) {
		if choice == 0 {
			return NativeAnswerCandidate{}, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: native permission has no original %s option; the question remains pending", kind)
		}
		return prepareNativeAnswer(held, projection, nativeSelection{Choice: choice})
	}
	candidate, err := prepare(projection.allowOnce, "allow-once")
	if err != nil {
		return err
	}
	switch {
	case permission != nil:
		err = permission(candidate)
	case nativeOperation != nil:
		var receipt NativeAnswerReceipt
		receipt, err = nativeOperation(candidate)
		if err == nil {
			if receipt.Status != "queued" && receipt.Status != "delivered" {
				return fmt.Errorf("NATIVE_ANSWER_UNACCEPTED: the native operation has no exact original answer receipt")
			}
			return nil
		}
	default:
		return fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the current host has no request-specific permission channel; the original native question remains pending")
	}
	if errors.Is(err, ErrHostPermissionRejected) {
		candidate, err = prepare(projection.rejectOnce, "reject-once")
	}
	if err != nil {
		return err
	}
	return held.submitRelayedAnswer(candidate, source)
}

func readNativePermission(record map[string]any, projection nativeInteractionProjection, callback func(any) error) (nativeSelection, error) {
	options, positions := []any{}, []int{}
	for i, option := range listOf(record["options"]) {
		if i+1 == projection.allowOnce || i+1 == projection.rejectOnce {
			options = append(options, option)
			positions = append(positions, i+1)
		}
	}
	options = append(options, map[string]any{"label": "取消"})
	positions = append(positions, 0)

	message := textOf(projection.summary)
	if message == "" || projection.summary == nil {
		message = "原生操作请求许可"
	}
	message += fmt.Sprintf("\n请求 %s", strings.Join(strings.Fields(textOf(record["request_id"])), " "))
	if len(projection.operation) > 0 {
		operation, err := json.MarshalIndent(projection.operation, "", "  ")
		if err != nil {
			return nativeSelection{}, err
		}
		message += "\n" + string(operation)
	}
	answer, err := readNativeRelayForm(callback, message, map[string]any{"choice": nativeOrdinalProperty(options)}, []string{"choice"})
	if err != nil {
		return nativeSelection{}, err
	}
	position, err := nativeOrdinal(answer["choice"], len(positions))
	if err != nil {
		return nativeSelection{}, err
	}
	choice := positions[position-1]
	return nativeSelection{Choice: choice, Cancel: choice == 0}, nil
}

func nativeOrdinalProperty(options []any) map[string]any {
	entries := []any{}
	for i, option := range options {
		entry := map[string]any{"const": strconv.Itoa(i + 1), "title": textOf(nativeOptionLabel(option, i+1))}
		if description, ok := getOf(option, "description").(string); ok {
			entry["description"] = description
		}
		entries = append(entries, entry)
	}
	return map[string]any{"type": "string", "title": "Choice", "oneOf": entries}
}

func readNativeRelayForm(callback func(any) error, message string, properties map[string]any, required []string) (map[string]json.RawMessage, error) {
	form := Form{Message: message, RequestedSchema: map[string]any{"type": "object", "properties": properties, "required": required}}
	return readNativeFormAnswer(&form, callback)
}

func readNativeFormAnswer(form *Form, callback func(any) error) (map[string]json.RawMessage, error) {
	if err := callback(form); err != nil {
		return nil, err
	}
	return nativeFormAnswer(form)
}

func nativeFormAnswer(form *Form) (map[string]json.RawMessage, error) {
	switch form.Action {
	case "decline", "cancel":
		return nil, formActionError(form.Action)
	case "", "accept":
	default:
		return nil, fmt.Errorf("native confirmation has no supported host action")
	}
	var answer map[string]json.RawMessage
	if err := StrictDecode(form.Content, &answer); err != nil {
		return nil, err
	}
	if answer == nil {
		return nil, fmt.Errorf("native response requires original form content")
	}
	for name := range answer {
		if bytes.Equal(bytes.TrimSpace(answer[name]), []byte("null")) {
			return nil, fmt.Errorf("native response contains a null form value")
		}
		if _, ok := objectOrEmpty(form.RequestedSchema["properties"])[name]; !ok {
			return nil, fmt.Errorf("native response contains an undeclared field %q", name)
		}
	}
	for _, name := range nativeStringValues(form.RequestedSchema["required"], "") {
		if len(answer[name]) == 0 {
			return nil, fmt.Errorf("native response omits required field %q", name)
		}
	}
	return answer, nil
}

func nativeOrdinal(raw json.RawMessage, count int) (int, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, fmt.Errorf("select an original displayed option")
	}
	position, err := strconv.Atoi(text)
	if err != nil || position < 1 || position > count || strconv.Itoa(position) != text {
		return 0, fmt.Errorf("select an original displayed option")
	}
	return position, nil
}

type nativeQuestionFields struct {
	FormChoiceText
	optionCount int
}

func (fields nativeQuestionFields) response(answer map[string]json.RawMessage) (nativeQuestionResponse, error) {
	response := nativeQuestionResponse{}
	if raw, ok := answer[fields.Choice]; ok {
		position, err := nativeOrdinal(raw, fields.optionCount)
		if err != nil {
			return nativeQuestionResponse{}, err
		}
		response.Choices = append(response.Choices, position)
	}
	for i, name := range fields.OptionFields {
		if raw, ok := answer[name]; ok {
			var selected bool
			if err := json.Unmarshal(raw, &selected); err != nil {
				return nativeQuestionResponse{}, err
			}
			if selected {
				response.Choices = append(response.Choices, i+1)
			}
		}
	}
	if raw, ok := answer[fields.Text]; ok {
		if err := json.Unmarshal(raw, &response.Text); err != nil {
			return nativeQuestionResponse{}, err
		}
	}
	return response, nil
}

func readNativeQuestionForm(projection nativeInteractionProjection, callback func(any) error) (nativeSelection, error) {
	if len(projection.questions) == 0 {
		return nativeSelection{}, fmt.Errorf("native input has no original questions")
	}
	properties := map[string]any{}
	required := []string{}
	var messages []string
	var groups []FormChoiceText
	var title string
	joined := len(projection.questions) > 1
	fields := make([]nativeQuestionFields, len(projection.questions))
	for i, question := range projection.questions {
		header, _ := getOf(question, "header").(string)
		message := textOf(getOf(question, "question"))
		if detail, _ := getOf(question, "detail").(string); detail != "" {
			message += "\n\n" + detail
		}
		suffix := ""
		if joined {
			suffix = "_" + strconv.Itoa(i+1)
			number := fmt.Sprintf("第%d题", i+1)
			if header != "" {
				number += "：" + header
			}
			header = number
			message = header + "\n\n" + message
		} else {
			title = header
		}
		messages = append(messages, message)

		options := listOf(getOf(question, "options"))
		questionFields := &fields[i]
		questionFields.optionCount = len(options)
		freeText := projection.freeText(question)
		if len(options) > 0 {
			questionFields.Choice = "choice" + suffix
			if projection.multiple(question) {
				for j, option := range options {
					name := "option" + suffix + "_" + strconv.Itoa(j+1)
					title := textOf(nativeOptionLabel(option, j+1))
					if joined {
						title = header + " — " + title
					}
					property := map[string]any{"type": "boolean", "title": title}
					if description, ok := getOf(option, "description").(string); ok {
						property["description"] = description
					}
					properties[name] = property
					questionFields.OptionFields = append(questionFields.OptionFields, name)
				}
			} else {
				property := nativeOrdinalProperty(options)
				property["title"] = cmp.Or(header, "请选择")
				properties[questionFields.Choice] = property
				if !freeText {
					required = append(required, questionFields.Choice)
				}
			}
		}
		if freeText {
			questionFields.Text = "text" + suffix
			textTitle := "其他说明（选填）"
			if len(options) == 0 {
				textTitle = cmp.Or(header, "请填写回答")
				if !joined || !projection.allowSkip {
					required = append(required, questionFields.Text)
				}
			} else if joined {
				textTitle = header + " — " + textTitle
			}
			properties[questionFields.Text] = map[string]any{"type": "string", "title": textTitle}
		}
		if len(options) > 0 && freeText {
			groups = append(groups, questionFields.FormChoiceText)
		}
	}
	form := Form{
		Message: strings.Join(messages, "\n\n"), Questions: groups,
		RequestedSchema: map[string]any{"type": "object", "properties": properties, "required": required},
	}
	if title != "" {
		form.RequestedSchema["title"] = title
	}
	answer, err := readNativeFormAnswer(&form, callback)
	if err != nil {
		return nativeSelection{}, err
	}
	selection := nativeSelection{Responses: make([]nativeQuestionResponse, len(fields))}
	for i, field := range fields {
		response, err := field.response(answer)
		if err != nil {
			return nativeSelection{}, err
		}
		selection.Responses[i] = response
	}
	return selection, nil
}

func readNativeInteraction(record map[string]any, projection nativeInteractionProjection, callback func(any) error) (nativeSelection, error) {
	switch {
	case projection.workerForm != nil:
		original := projection.workerForm.Form
		form := &Form{Message: original.Message, RequestedSchema: original.RequestedSchema, Questions: original.Questions}
		if _, err := readNativeFormAnswer(form, callback); err != nil {
			var action formActionError
			if !errors.As(err, &action) || action != "decline" {
				return nativeSelection{}, err
			}
		}
		if form.Action == "" {
			form.Action = "accept"
		}
		return nativeSelection{workerReply: form}, nil
	case projection.permission:
		return readNativePermission(record, projection, callback)
	case projection.encode != nil:
		return readNativeQuestionForm(projection, callback)
	case projection.form:
		return readNativeElicitationForm(record, projection, callback)
	default:
		return nativeSelection{}, fmt.Errorf("unsupported native question method %v; the original question remains pending", record["method"])
	}
}

func nativeOptionLabel(option any, fallback any) any {
	for _, key := range []string{"label", "name", "decision", "value", "kind"} {
		if value := getOf(option, key); value != nil {
			return value
		}
	}
	return fallback
}
