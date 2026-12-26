package harness

import (
	"fmt"
	"path/filepath"
	"strings"

	"formal-gates/internal/jsondoc"
)

// A projection contains only the original protocol's question semantics.
// CLI, forms and answer recovery derive it from the same persisted body.
type nativeInteractionProjection struct {
	questions      []any
	optionKey      string
	freeText       func(any) bool
	multiSelectKey string
	decline        bool
	allowSkip      bool
	encode         func([]nativeQuestionAnswer) any
	form           bool
	permission     bool
	allowOnce      int
	rejectOnce     int
	summary        any
	operation      map[string]any
	inputIdentity  nativeInputIdentity
	workerForm     *hostWorkerFormOwner
}

func (p nativeInteractionProjection) multiple(question any) bool {
	key := p.multiSelectKey
	if key == "" {
		key = "multiSelect"
	}
	return jsondoc.Get(question, key) == true
}

func readNativeInteractionImplementation(directory string) (nativeImplementation, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nativeImplementation{}, err
	}
	return nativeImplementationFor(nativeSelectionString(jsondoc.Get(request, "provider")))
}

func readNativeInteractionProjection(directory string, record map[string]any) (nativeInteractionProjection, error) {
	if record["method"] == hostWorkerFormMethod {
		owner, err := readHostWorkerFormOwner(record)
		return nativeInteractionProjection{workerForm: &owner, summary: owner.Form.Message}, err
	}
	implementation, err := readNativeInteractionImplementation(directory)
	if err != nil {
		return nativeInteractionProjection{}, err
	}
	return implementation.projectInteraction(record), nil
}

func (implementation nativeImplementation) projectInteraction(record map[string]any) nativeInteractionProjection {
	projection := nativeInteractionProjection{}
	if implementation.interactionSpec != nil {
		if spec := implementation.interactionSpec(nativeSelectionString(record["method"]), record); spec != nil && spec.project != nil {
			projection = spec.project(record)
		}
	}
	if projection.summary == nil {
		projection.summary = record["summary"]
	}
	hasOperation := projection.operation != nil
	if !hasOperation {
		projection.operation = nativePickParams(record, "toolName", "tool_name", "tool_use_id", "input", "command", "cwd", "permissions", "message", "url")
	}
	for key, value := range projection.operation {
		if value == nil {
			delete(projection.operation, key)
		}
	}
	if !hasOperation && len(projection.operation) == 0 {
		projection.operation = nil
	}
	return projection
}

func nativeDecisionPermission(record map[string]any) nativeInteractionProjection {
	projection := nativeInteractionProjection{permission: true}
	for i, option := range jsondoc.List(record["options"]) {
		switch decision := jsondoc.Get(option, "decision"); {
		case decision == "accept" && projection.allowOnce == 0:
			projection.allowOnce = i + 1
		case decision == "decline" && projection.rejectOnce == 0:
			projection.rejectOnce = i + 1
		}
	}
	return projection
}

func nativeToolQuestion(record map[string]any) nativeInteractionProjection {
	questions := jsondoc.List(jsondoc.Get(record["input"], "questions"))
	return nativeInteractionProjection{
		questions: questions, optionKey: "label", multiSelectKey: "multiSelect", decline: true,
		freeText: func(any) bool { return true },
		encode: func(responses []nativeQuestionAnswer) any {
			answers := map[string]any{}
			for i, question := range questions {
				values := responses[i].values()
				texts := make([]string, len(values))
				for j, value := range values {
					texts[j] = jsondoc.Text(value)
				}
				answers[jsondoc.Text(jsondoc.Get(question, "question"))] = strings.Join(texts, ", ")
			}
			return answers
		},
	}
}

func nativeFormActionSelection(record map[string]any, projection nativeInteractionProjection, action string) (nativeSelection, error) {
	if action == "cancel" {
		return nativeSelection{Cancel: true}, nil
	}
	if projection.decline && action == "decline" {
		return nativeSelection{Decline: true}, nil
	}
	if projection.form {
		for i, option := range jsondoc.List(record["options"]) {
			if jsondoc.Get(option, "decision") == action || jsondoc.Get(option, "value") == action {
				return nativeSelection{Choice: i + 1}, nil
			}
		}
	}
	return nativeSelection{}, fmt.Errorf("native question %v has no original %s action; the question remains pending", record["method"], action)
}

type nativeQuestionAnswer struct {
	Options []any
	Text    string
}

func (a nativeQuestionAnswer) values() []any {
	values := append([]any{}, a.Options...)
	if a.Text != "" {
		values = append(values, a.Text)
	}
	return values
}
