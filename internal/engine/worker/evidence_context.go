package worker

import (
	"encoding/json"
	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"strings"
)

// promptCheck keeps actual execution observations; request and receipt bindings
// remain in Material.Input for program admission and recovery.
func promptCheck(e protocol.CheckEvidence) map[string]any {
	return map[string]any{"exitCode": e.ExitCode, "error": e.Error, "stdout": e.Stdout, "stderr": e.Stderr, "stdoutText": e.StdoutText, "stderrText": e.StderrText, "tool": e.Tool, "environment": e.Environment, "invocation": e.Invocation, "goTestName": e.GoTestName, "goResult": e.GoResult}
}

func promptChecks(checks []protocol.CheckEvidence) []any {
	result := make([]any, 0, len(checks))
	for _, check := range checks {
		result = append(result, promptCheck(check))
	}
	return result
}

func promptRecords(records []coverage.ExecutionRecord, execution bool) []any {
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
