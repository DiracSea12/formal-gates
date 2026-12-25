package worker

import (
	"encoding/json"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"strings"
)

// ContextStreams holds original bytes by their issued operation position.
type ContextStreams map[int]string

func contextStream(sections map[string][]any, section string, entry, record int, text string) any {
	entries := sections[section]
	if len(entries) < entry {
		entries = append(entries, make([]any, entry-len(entries))...)
	}
	streams, ok := entries[entry-1].(ContextStreams)
	if !ok {
		streams = make(ContextStreams)
		entries[entry-1] = streams
	}
	streams[record] = text
	sections[section] = entries
	return map[string]any{"section": section, "entry": entry, "record": record}
}

// promptCheck keeps actual execution observations; request and receipt bindings
// remain in Material.Input for program admission and recovery.
func promptCheck(e workflow.CheckEvidence) map[string]any {
	return map[string]any{"exitCode": e.ExitCode, "error": e.Error, "stdout": e.Stdout, "stderr": e.Stderr, "stdoutText": e.StdoutText, "stderrText": e.StderrText, "tool": e.Tool, "environment": e.Environment, "invocation": e.Invocation, "goTestName": e.GoTestName, "goResult": e.GoResult}
}

// comparisonCheck refers to the original output, which owner names the streams of.
func comparisonCheck(sections map[string][]any, owner string, entry, record int, e workflow.CheckEvidence) map[string]any {
	result := promptCheck(e)
	result["stdoutText"] = contextStream(sections, owner+"stdout", entry, record, e.StdoutText)
	result["stderrText"] = contextStream(sections, owner+"stderr", entry, record, e.StderrText)
	return result
}

// separateRecordOutput refers a saved execution record to its original output.
func separateRecordOutput(sections map[string][]any, entry int, record any) {
	rows, _ := record.(map[string]any)["observation"].([]any)
	for index, row := range rows {
		fields := row.(map[string]json.RawMessage)
		for _, name := range []string{"stdout", "stderr"} {
			var text string
			if json.Unmarshal(fields[name+"Text"], &text) == nil {
				fields[name+"Text"], _ = json.Marshal(contextStream(sections, "failure"+name, entry, index+1, text))
			}
		}
	}
}

func commandContext(sections map[string][]any, section string, entry, record int, operation qa.Operation) map[string]any {
	value := map[string]any{"kind": operation.Kind}
	if len(operation.Argv) != 0 {
		value["argv"] = operation.Argv
	}
	if operation.Command != "" {
		value["command"] = operation.Command
	}
	if operation.Stdin != "" {
		value["stdin"] = contextStream(sections, section, entry, record, operation.Stdin)
	}
	return value
}

func commandContexts(sections map[string][]any, section string, entry int, operations []qa.Operation) []any {
	values := make([]any, 0, len(operations))
	for i, operation := range operations {
		values = append(values, commandContext(sections, section, entry, i+1, operation))
	}
	return values
}

func promptRecords(records []qa.ExecutionRecord, execution bool) []any {
	result := make([]any, 0, len(records))
	for _, record := range records {
		value := map[string]any{"reviewKind": record.ReviewKind, "sourceId": record.SourceID, "pointId": record.PointID, "caseId": record.CaseID, "result": record.Result, "comparison": record.Comparison}
		if execution {
			// ExecutionFact.Render owns this newline-separated JSON representation.
			// Plain semantic text is retained without interpreting its contents.
			for _, field := range []struct{ name, text string }{{"procedure", record.Procedure}, {"observation", record.Observation}} {
				rows := []any{}
				structured := field.text != ""
				for _, line := range strings.Split(field.text, "\n") {
					var original map[string]json.RawMessage
					if json.Unmarshal([]byte(line), &original) != nil || original == nil {
						structured = false
						break
					}
					if field.name == "procedure" && original["operation"] == nil || field.name == "observation" && (original["actionId"] == nil || original["parametersDigest"] == nil) {
						structured = false
						break
					}
					projected := map[string]json.RawMessage{}
					names := []string{"source", "ordinal", "operation", "goTestRef", "invocation"}
					if field.name == "observation" {
						names = []string{"exitCode", "error", "stdout", "stderr", "stdoutText", "stderrText", "tool", "environment", "invocation", "goTestName", "goResult"}
					}
					for _, name := range names {
						if original[name] != nil {
							projected[name] = original[name]
						}
					}
					rows = append(rows, projected)
				}
				if structured {
					value[field.name] = rows
				} else {
					value[field.name] = field.text
				}
			}
		}
		result = append(result, value)
	}
	return result
}
