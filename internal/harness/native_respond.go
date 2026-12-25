package harness

// Native permission decisions bind the original pending request before confirmation.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func nativePendingPath(directory string) string {
	return filepath.Join(directory, "interaction-pending.json")
}
func nativeAnswerPath(directory string) string {
	return filepath.Join(directory, "interaction-answer.json")
}

// Submission and pending transitions share one cross-process transaction.
// The lock carries no decision; the original pending and answer remain authoritative.
func lockNativeAnswer(directory string) (func(), error) {
	return acquireNativeAnswer(directory, true)
}

func acquireNativeAnswer(directory string, wait bool) (func(), error) {
	acquire := coordination.AcquirePath
	if wait {
		acquire = coordination.AcquirePathWaiting
	}
	return acquire(filepath.Join(directory, "interaction-answer.lock"), "native answer")
}

func readNativePendings(directory string) ([]any, error) {
	value, err := readJSONFile(nativePendingPath(directory))
	if os.IsNotExist(err) {
		return []any{}, nil
	}
	if err != nil {
		return nil, err
	}
	records, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("native pending evidence must be an array")
	}
	return records, nil
}

type nativeQuestionResponse struct {
	Choices []int  `json:"choices,omitempty"`
	Text    string `json:"text,omitempty"`
}
type nativeSelection struct {
	Choice      int                      `json:"choice,omitempty"`
	Responses   []nativeQuestionResponse `json:"responses,omitempty"`
	Values      []any                    `json:"values,omitempty"`
	Cancel      bool                     `json:"cancel,omitempty"`
	Decline     bool                     `json:"decline,omitempty"`
	workerReply *Form
}
type NativeAnswerCandidate struct {
	Directory string          `json:"directory"`
	Pending   map[string]any  `json:"pending"`
	Selection nativeSelection `json:"selection"`
}

type nativeHeldQuestion struct {
	Directory string
	Record    map[string]any
}

func nativeDecisionOptions(decisions []any) []any {
	options := make([]any, 0, len(decisions))
	for _, decision := range decisions {
		options = append(options, map[string]any{"value": textOf(decision), "decision": decision})
	}
	return options
}

func nativePendingBinding(record map[string]any) map[string]any {
	original := map[string]any{}
	for key, value := range record {
		if key != "updated_at" {
			original[key] = value
		}
	}
	return original
}

func nativeOption(options any, position int) (map[string]any, error) {
	choices := listOf(options)
	if position < 1 || position > len(choices) {
		return nil, fmt.Errorf("select an original displayed option")
	}
	return objectOrEmpty(choices[position-1]), nil
}

func assembleNativeAnswerFromDirectory(directory string, record map[string]any, selection nativeSelection) (map[string]any, error) {
	projection, err := readNativeInteractionProjection(directory, record)
	if err != nil {
		return nil, err
	}
	return assembleNativeAnswer(record, projection, selection)
}

func assembleNativeAnswer(record map[string]any, projection nativeInteractionProjection, selection nativeSelection) (map[string]any, error) {
	answer := map[string]any{"request_id": record["request_id"], "cancel": selection.Cancel}
	if projection.workerForm != nil {
		reply := selection.workerReply
		original := &projection.workerForm.Form
		if reply == nil || reply.Message != original.Message ||
			!proofcodec.ValuesEqual(reply.RequestedSchema, original.RequestedSchema) || !proofcodec.ValuesEqual(reply.Questions, original.Questions) {
			return nil, fmt.Errorf("host worker answer requires the original question and real form response")
		}
		if selection.Cancel || selection.Decline || selection.Choice != 0 || len(selection.Responses) != 0 || len(selection.Values) != 0 {
			return nil, fmt.Errorf("host worker answer requires its original form response only")
		}
		if reply.Action != "decline" {
			if reply.Action != "accept" {
				return nil, fmt.Errorf("host worker answer must be accepted or explicitly declined")
			}
			values, err := nativeFormAnswer(reply)
			if err != nil {
				return nil, err
			}
			if err := validateNativeInputValues(original.RequestedSchema, values); err != nil {
				return nil, err
			}
		}
		answer["answers"] = reply
		return answer, nil
	}
	if selection.workerReply != nil {
		return nil, fmt.Errorf("unexpected host worker response")
	}
	if selection.Decline {
		if !projection.decline || selection.Cancel {
			return nil, fmt.Errorf("this question has no separate decline action")
		}
		answer["decline"] = true
	}
	if selection.Cancel || selection.Decline {
		if selection.Choice != 0 || len(selection.Responses) != 0 || len(selection.Values) != 0 {
			return nil, fmt.Errorf("cancel or decline has no option responses")
		}
		return answer, nil
	}
	questions := projection.questions
	if projection.encode != nil {
		if len(selection.Values) != 0 {
			return nil, fmt.Errorf("this question has no form values")
		}
		if len(selection.Responses) != len(questions) {
			return nil, fmt.Errorf("answer each displayed question in order")
		}
		answers := make([]nativeQuestionAnswer, len(questions))
		answered := false
		for i, question := range questions {
			response := selection.Responses[i]
			if projection.multiSelectKey != "" && !projection.multiple(question) && len(response.Choices) > 1 {
				return nil, fmt.Errorf("this question accepts one option")
			}
			values := []any{}
			for _, position := range response.Choices {
				option, err := nativeOption(getOf(question, "options"), position)
				if err != nil {
					return nil, err
				}
				values = append(values, option[projection.optionKey])
			}
			if response.Text != "" {
				if !projection.freeText(question) {
					return nil, fmt.Errorf("this question does not offer free text")
				}
			}
			if len(values) == 0 && response.Text == "" {
				if !projection.allowSkip {
					return nil, fmt.Errorf("each question needs an option or free text")
				}
			} else {
				answered = true
			}
			answers[i] = nativeQuestionAnswer{Options: values, Text: response.Text}
		}
		if projection.allowSkip && !answered {
			return nil, fmt.Errorf("native input requires an original answer; decline or cancel to leave it unanswered")
		}
		answer["answers"] = projection.encode(answers)
		return answer, nil
	}
	if len(selection.Responses) != 0 {
		return nil, fmt.Errorf("this interaction accepts a displayed option")
	}
	option, err := nativeOption(record["options"], selection.Choice)
	if err != nil {
		return nil, err
	}
	identity := option["optionId"]
	if identity == nil {
		identity = option["value"]
	}
	if identity == nil {
		return nil, fmt.Errorf("original option has no protocol identity")
	}
	answer["option"] = identity
	if projection.form && identity == "accept" && record["mode"] != "url" {
		names := nativeFormFields(record)
		if len(selection.Values) != len(names) {
			return nil, fmt.Errorf("supply the displayed form values in order")
		}
		content := map[string]any{}
		properties := objectOrEmpty(getOf(getOf(record, "requestedSchema"), "properties"))
		for i, name := range names {
			value := selection.Values[i]
			if value == nil {
				required := false
				for _, field := range listOf(getOf(getOf(record, "requestedSchema"), "required")) {
					required = required || field == name
				}
				if required {
					return nil, fmt.Errorf("supply required form field %q", name)
				}
				continue
			}
			value, err = nativeFormSelectedValue(objectOrEmpty(properties[name]), value)
			if err != nil {
				return nil, err
			}
			content[name] = value
		}
		answer["answers"] = content
	} else if len(selection.Values) != 0 {
		return nil, fmt.Errorf("this question has no form values")
	}
	return answer, nil
}

func nativeFormFields(record map[string]any) []string {
	names := []string{}
	for name := range objectOrEmpty(getOf(getOf(record, "requestedSchema"), "properties")) {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func nativeRunQuestions(run string) ([]nativeHeldQuestion, error) {
	return scanNativeQuestions(run, true)
}

// Numbered lookups need a complete list. Automatic relays revisit busy
// executions on their next scan.
func scanNativeQuestions(run string, wait bool) ([]nativeHeldQuestion, error) {
	info, err := os.Stat(run)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("run directory is unavailable")
	}
	files, err := proofcodec.NativePendingFiles(run)
	if err != nil {
		return nil, err
	}
	questions := []nativeHeldQuestion{}
	for _, path := range files {
		directory := resolveNativePath(filepath.Dir(path))
		records, err := nativeUnansweredRecords(directory, wait)
		if err != nil {
			return nil, err
		}
		for _, raw := range records {
			record := objectOrEmpty(raw)
			if record["status"] == "pending" {
				held := nativeHeldQuestion{directory, record}
				active, err := held.active()
				if err != nil {
					return nil, err
				}
				if active {
					questions = append(questions, held)
				}
			}
		}
	}
	return questions, nil
}

func nativeUnansweredRecords(directory string, wait bool) ([]any, error) {
	unlock, err := acquireNativeAnswer(directory, wait)
	var busy *coordination.LockHeldError
	if !wait && errors.As(err, &busy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := os.Stat(nativeAnswerPath(directory)); err == nil {
		return nil, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	records, err := readNativePendings(directory)
	if err != nil {
		return nil, err
	}
	unanswered := make([]any, 0, len(records))
	for _, raw := range records {
		claimed, err := nativeAnswerClaimed(directory, objectOrEmpty(raw))
		if err != nil {
			return nil, err
		}
		if !claimed {
			unanswered = append(unanswered, raw)
		}
	}
	return unanswered, nil
}

// A consumed decision belongs to its original request and connection even
// while the sender releases its locks to write the external channel.
func nativeAnswerClaimed(directory string, pending map[string]any) (bool, error) {
	_, err := readNativeConsumedAnswer(directory, pending)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func nativePendingForBinding(records []any, binding map[string]any) map[string]any {
	for _, raw := range records {
		record := objectOrEmpty(raw)
		if record["status"] == "pending" && proofcodec.ValuesEqual(nativePendingBinding(record), binding) {
			return record
		}
	}
	return nil
}

func nativeQuestionCurrent(held nativeHeldQuestion) (bool, error) {
	records, err := nativeUnansweredRecords(held.Directory, true)
	if err != nil {
		return false, err
	}
	return nativePendingForBinding(records, nativePendingBinding(held.Record)) != nil, nil
}

func prepareNativeAnswer(held nativeHeldQuestion, projection nativeInteractionProjection, selection nativeSelection) (NativeAnswerCandidate, error) {
	if held.Record["status"] != "pending" {
		return NativeAnswerCandidate{}, fmt.Errorf("select a current pending question")
	}
	_, err := assembleNativeAnswer(held.Record, projection, selection)
	if err != nil {
		return NativeAnswerCandidate{}, err
	}
	return NativeAnswerCandidate{resolveNativePath(held.Directory), nativePendingBinding(held.Record), selection}, nil
}

func readNativePermissionProjection(directory string, record map[string]any) (nativeInteractionProjection, error) {
	projection, err := readNativeInteractionProjection(directory, record)
	if err == nil && !projection.permission {
		err = fmt.Errorf("native respond only accepts permission requests; answer this question in its original native form")
	}
	return projection, err
}

func submitNativeAnswer(candidate NativeAnswerCandidate, confirmationSource string) error {
	unlock, err := lockNativeAnswer(candidate.Directory)
	if err != nil {
		return err
	}
	defer unlock()
	records, err := readNativePendings(candidate.Directory)
	if err != nil {
		return err
	}
	original := nativePendingForBinding(records, candidate.Pending)
	if original == nil {
		return fmt.Errorf("native question changed or is no longer pending")
	}
	if claimed, err := nativeAnswerClaimed(candidate.Directory, original); err != nil {
		return err
	} else if claimed {
		return fmt.Errorf("the original answer has already been consumed")
	}
	projection, err := readNativeInteractionProjection(candidate.Directory, original)
	if err != nil {
		return err
	}
	answer, err := assembleNativeAnswer(original, projection, candidate.Selection)
	if err != nil {
		return err
	}
	answer["connection"] = original["connection"]
	if _, err := os.Stat(nativeAnswerPath(candidate.Directory)); err == nil {
		return fmt.Errorf("the job has not consumed the previous answer yet")
	} else if !os.IsNotExist(err) {
		return err
	}
	answer["written_at"] = time.Now().UTC().Format(time.RFC3339)
	if confirmationSource != "" && (projection.permission || confirmationSource != string(host.ConfirmationHostPermission)) {
		answer["confirmation"] = confirmationSource
	}
	return writeAtomicJSON(nativeAnswerPath(candidate.Directory), answer)
}

func (file *NativeDecisionFile) Submit(source string, confirmation func(any) error) error {
	candidate := file.NativeAnswerCandidate
	projection, err := readNativePermissionProjection(candidate.Directory, candidate.Pending)
	if err != nil {
		return err
	}
	if _, err := assembleNativeAnswer(candidate.Pending, projection, candidate.Selection); err != nil {
		return err
	}
	current, err := nativeQuestionCurrent(nativeHeldQuestion{candidate.Directory, candidate.Pending})
	if err != nil {
		return err
	}
	if !current {
		return fmt.Errorf("native question changed, is no longer pending, or has a previous answer")
	}
	if confirmation == nil {
		return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: request confirm_native through the current host's formal-gates MCP service")
	}
	if err := confirmation(candidate); err != nil {
		return err
	}
	confirmed, err := atomicfile.ReadFile(file.path)
	if err != nil {
		return err
	}
	if !bytes.Equal(file.body, confirmed) {
		return fmt.Errorf("native decision candidate changed while awaiting the host")
	}
	return submitNativeAnswer(candidate, source)
}

// NativeRespondFlags publishes a permission decision through the caller unless an exact file was selected.
func NativeRespondFlags(errout io.Writer, confirmationSource string, confirmation func(any) error, publish func(NativeAnswerCandidate) error) (*flag.FlagSet, func() int) {
	flags := flag.NewFlagSet("native respond", flag.ContinueOnError)
	flags.SetOutput(errout)
	run := flags.String("run", "", "original run directory")
	question := flags.Int("question", 1, "displayed pending permission request")
	choice := flags.Int("choice", 0, "displayed permission option")
	cancel := flags.Bool("cancel", false, "cancel the permission request")
	save := flags.String("save-decision", "", "save a complete permission decision candidate")
	confirmed := flags.String("decision-file", "", "confirm the original saved permission decision")
	return flags, func() int {
		if *confirmed != "" {
			if flags.NFlag() != 1 {
				fmt.Fprintln(errout, "confirm only the original --decision-file")
				return 2
			}
			file, err := readNativeDecisionFile(*confirmed)
			if err == nil {
				err = file.Submit(confirmationSource, confirmation)
			}
			if err != nil {
				fmt.Fprintln(errout, err)
				return 1
			}
			return 0
		}
		if *run == "" {
			fmt.Fprintln(errout, "prepare with --run and a numeric choice or cancel; confirm with --decision-file")
			return 2
		}
		candidate, err := prepareNativePermissionDecision(*run, *question, nativeSelection{Choice: *choice, Cancel: *cancel})
		if err == nil {
			if *save != "" {
				err = writeAtomicJSON(*save, candidate)
			} else {
				err = publish(candidate)
			}
		}
		if err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
		return 0
	}
}

func prepareNativePermissionDecision(run string, question int, selection nativeSelection) (NativeAnswerCandidate, error) {
	held, err := nativeQuestionAt(run, question)
	if err != nil {
		return NativeAnswerCandidate{}, err
	}
	projection, err := readNativePermissionProjection(held.Directory, held.Record)
	if err != nil {
		return NativeAnswerCandidate{}, err
	}
	return prepareNativeAnswer(held, projection, selection)
}

func nativeQuestionAt(run string, position int) (nativeHeldQuestion, error) {
	questions, err := nativeRunQuestions(run)
	if err != nil {
		return nativeHeldQuestion{}, err
	}
	if position < 1 || position > len(questions) {
		return nativeHeldQuestion{}, fmt.Errorf("select a current displayed native question")
	}
	return questions[position-1], nil
}

// NativeRequestPayloadDirectory uses the original displayed request binding.
func NativeRequestPayloadDirectory(run string, position int) (string, error) {
	held, err := nativeQuestionAt(run, position)
	if err != nil {
		return "", err
	}
	return proofcodec.NativeInputPayloadDirectory(held.Directory, held.Record)
}

func nativeFormValue(property map[string]any, value string) (any, error) {
	switch property["type"] {
	case "string":
		return value, nil
	case "boolean":
		value = strings.TrimSpace(value)
		if value != "true" && value != "false" {
			return nil, fmt.Errorf("a boolean form value is true or false")
		}
		return value == "true", nil
	case "integer", "number":
		value = strings.TrimSpace(value)
		var number json.Number
		if err := json.Unmarshal([]byte(value), &number); err != nil || number.String() != value || property["type"] == "integer" && strings.ContainsAny(value, ".eE") {
			return nil, fmt.Errorf("supply a %s form value", property["type"])
		}
		return number, nil
	default:
		return nil, fmt.Errorf("form field has unsupported type %q", property["type"])
	}
}

func nativeQuestionView(record map[string]any, projection nativeInteractionProjection, position int) map[string]any {
	view := map[string]any{"question": position, "summary": projection.summary}
	options := []any{}
	for i, option := range listOf(record["options"]) {
		label := nativeOptionLabel(option, i+1)
		options = append(options, map[string]any{"choice": i + 1, "label": label})
	}
	view["options"] = options
	if projection.operation != nil {
		view["operation"] = projection.operation
	}
	if questions := projection.questions; len(questions) != 0 {
		view["summary"] = "Native input"
		rows := []any{}
		for i, raw := range questions {
			row := map[string]any{"question": i + 1, "text": getOf(raw, "question"), "freeText": projection.freeText(raw)}
			if header, present := entryOf(raw, "header"); present {
				row["header"] = header
			}
			if projection.multiSelectKey != "" {
				if multiple := getOf(raw, projection.multiSelectKey); multiple != nil {
					row["multiSelect"] = multiple
				}
			}
			choices := []any{}
			for j, option := range listOf(getOf(raw, "options")) {
				choices = append(choices, map[string]any{"choice": j + 1, "label": getOf(option, "label"), "description": getOf(option, "description")})
			}
			row["options"] = choices
			rows = append(rows, row)
		}
		view["questions"] = rows
		view["options"] = []any{}
	}
	if projection.form && record["mode"] != "url" {
		if record["message"] != nil {
			view["summary"] = nativeElicitationMessage(record)
		}
		fields := []any{}
		properties := objectOrEmpty(getOf(getOf(record, "requestedSchema"), "properties"))
		for i, name := range nativeFormFields(record) {
			property := objectOrEmpty(properties[name])
			label := getOrOf(property, "title", name)
			field := map[string]any{"field": i + 1, "label": label, "type": property["type"], "description": property["description"]}
			if choices := FormOptions(property); len(choices) != 0 {
				options := []any{}
				for i, choice := range choices {
					option := map[string]any{"choice": i + 1, "label": getOf(choice, "label")}
					if description, ok := getOf(choice, "description").(string); ok {
						option["description"] = description
					}
					options = append(options, option)
				}
				field["options"] = options
			}
			fields = append(fields, field)
		}
		view["fields"] = fields
	}
	return view
}

func NativeShow(run string, out, errout io.Writer) int {
	questions, err := nativeRunQuestions(run)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	views := []any{}
	for i, question := range questions {
		projection, err := readNativeInteractionProjection(question.Directory, question.Record)
		if err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
		views = append(views, nativeQuestionView(question.Record, projection, i+1))
	}
	if err := json.NewEncoder(out).Encode(views); err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	return 0
}
