package harness

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/jsondoc"
)

func materialEditChecks(material *worker.Material) ([]plan.DevelopmentCheck, error) {
	if material == nil {
		return nil, nil
	}
	input := material.Input
	checks := worker.EditCheckDefinitions(input)
	if input.Validation != nil && input.Validation.Development != nil {
		for _, check := range checks {
			if check.Purpose == plan.CheckEdit && check.Command == "" {
				var commands []string
				if result := input.Validation.Development.Result; result != nil {
					commands = result.Validation.Development.Commands
				}
				var err error
				checks, err = plan.BindDevelopmentChecks(input.Validation.Development.Batch, commands)
				if err != nil {
					return nil, workflow.RejectPlanValidation(err)
				}
				break
			}
		}
	}
	var edits []plan.DevelopmentCheck
	for _, check := range checks {
		if check.Purpose == plan.CheckEdit {
			edits = append(edits, check)
		}
	}
	return edits, nil
}

// edit records the original authorized mutation before its local write. Its
// unfinished deterministic checks remain discoverable in the original job.
func (t *nativeWorkspaceTools) edit(ctx context.Context, raw json.RawMessage, paths []string, mutate func() (any, error)) (any, error) {
	if t.access.VerifyWrite != nil {
		if err := t.access.VerifyWrite(); err != nil {
			return nil, err
		}
	}
	if t.services.RecordWrites != nil {
		request, err := readJSONFile(filepath.Join(t.directory, "native-request.json"))
		if err != nil {
			return nil, err
		}
		if err := t.services.RecordWrites(t.directory, jsondoc.Object(request), paths); err != nil {
			return nil, recordFrozenWrite(t, err)
		}
	}
	declared, err := materialEditChecks(t.material)
	if err != nil {
		return nil, err
	}
	if len(declared) == 0 {
		return mutate()
	}
	fact := nativeToolFact{Kind: "edit", Content: raw, Checks: declared}
	if t.access.NativeEditCheck != nil {
		if t.callID == "" {
			return nil, fmt.Errorf("edit check requires the original native workspace call")
		}
		fact.CallID = t.callID
	}
	number, err := t.publish(fact)
	if err != nil {
		return nil, err
	}
	result, mutationErr := mutate()
	if mutationErr != nil {
		if _, err := t.completeEditChecks(ctx, number, mutationErr.Error()); err != nil {
			return nil, err
		}
		return nil, mutationErr
	}
	checks, err := t.completeEditChecks(ctx, number, "")
	if err != nil {
		return nil, err
	}
	value := result.(map[string]any)
	value["checks"] = checks
	return value, nil
}

// workspaceDigest uses the native provider's complete current source facts.
func (t *nativeWorkspaceTools) workspaceDigest() (string, error) {
	if t.material == nil {
		return "", fmt.Errorf("edit check requires its original registered workspace")
	}
	return worker.EditCheckWorkspaceDigest(t.material.Input, t.runtimeFiles)
}

func editFactChecks(fact nativeToolFact) ([]plan.DevelopmentCheck, map[string]any, error) {
	request, err := readJSONFile(filepath.Join(fact.Job, "native-request.json"))
	if err != nil {
		return nil, nil, err
	}
	if len(fact.Checks) == 0 {
		return nil, nil, fmt.Errorf("original edit fact has no issued verification calls")
	}
	return fact.Checks, jsondoc.Object(request), nil
}

func editCheckRequest(fact nativeToolFact, check plan.DevelopmentCheck, original map[string]any) (map[string]any, error) {
	argv, err := qa.CommandInvocation(check.Command)
	if err != nil {
		return nil, err
	}
	request := map[string]any{"kind": "approved-development-check", "argv": argv, "cwd": fact.Workspace, "stdin": "", "environment": map[string]any{"FORMAL_GATES_WORKSPACE": fact.Workspace}, "engine": original["engine"], "check": check, "edit_request": json.RawMessage(fact.Content), "native_request_digest": fact.RequestDigest}
	if fact.CallID != "" {
		request["native_call_id"] = fact.CallID
	}
	if confinement := signedGrant(original).Confinement; confinement != nil {
		request["confinement"] = confinement
	}
	body, err := jsondoc.CanonicalBody(request)
	if err != nil {
		return nil, err
	}
	value, err := jsondoc.Decode(body)
	return jsondoc.Object(value), err
}

func editCheckDirectory(fact nativeToolFact, number, check int) string {
	return workflow.NativeEditCheckDirectory(fact.Job, number, check+1)
}

func editCheckReceipt(directory string, request map[string]any) (map[string]any, error) {
	value, err := readJSONFile(filepath.Join(directory, "exit.json"))
	if err != nil {
		return nil, err
	}
	receipt := jsondoc.Object(value)
	if request["native_call_id"] != nil && receipt["mutation_error"] == nil {
		return verifyEditCheckReceipt(directory, request, jsondoc.Object(receipt["result"]), true)
	}
	return verifyEditCheckReceipt(directory, request, receipt, false)
}

func verifyEditCheckReceipt(directory string, request, receipt map[string]any, delegated bool) (map[string]any, error) {
	if delegated {
		if jsondoc.Text(receipt["environment_digest"]) == "" || receipt["source_digest"] != request["source_digest"] {
			return nil, fmt.Errorf("native edit check lacks its original source or environment evidence")
		}
		if receipt["dispatched"] == true {
			body, err := atomicfile.ReadFile(filepath.Join(directory, "process.json"))
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(body)) != jsondoc.Text(receipt["native_process_digest"]) {
				return nil, fmt.Errorf("native edit check physical result differs from its accepted receipt")
			}
			physical, err := jsondoc.Decode(body)
			if err != nil || jsondoc.Get(physical, "environment_digest") != receipt["environment_digest"] {
				return nil, fmt.Errorf("native edit check environment differs from its actual execution")
			}
			receipt["streams"] = jsondoc.Get(physical, "streams")
		}
	}
	if refusal := proofcodec.VerifyProcess(directory, receipt, request); refusal != "" {
		return nil, fmt.Errorf("%s", refusal)
	}
	return receipt, nil
}

// completeEditChecks observes receipts first and executes only unclaimed original
// requests. Live owners finish the original request; dead owners without a
// receipt retain an unknown effect and cannot grant another execution.
func (t *nativeWorkspaceTools) completeEditChecks(ctx context.Context, number int, mutationError string) ([]any, error) {
	fact, err := t.fact(number, "edit")
	if err != nil {
		return nil, err
	}
	checks, original, err := editFactChecks(fact)
	if err != nil {
		return nil, err
	}
	results := []any{}
	for index, check := range checks {
		if err := t.enterExecutionWindow(); err != nil {
			return nil, err
		}
		directory := editCheckDirectory(fact, number, index)
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, err
		}
		expected, err := editCheckRequest(fact, check, original)
		if err != nil {
			return nil, err
		}
		value, err := readJSONFile(filepath.Join(directory, "request.json"))
		request := jsondoc.Object(value)
		if os.IsNotExist(err) {
			source, err := t.workspaceDigest()
			if err != nil {
				return nil, err
			}
			request = expected
			request["source_digest"] = source
			if fact.CallID == "" {
				environment, err := executionEnvironmentDigest(request)
				if err != nil {
					return nil, err
				}
				request["environment_digest"] = environment
			}
			if err := writeAtomicJSON(filepath.Join(directory, "request.json"), request); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		} else if err := verifyEditCheckRequest(request, expected); err != nil {
			return nil, err
		}
		var receipt map[string]any
		if fact.CallID != "" && mutationError == "" {
			receipt, err = t.relayEditCheck(ctx, fact, number, index, directory, request)
			if err != nil {
				return nil, err
			}
		} else {
			receipt, err = editCheckReceipt(directory, request)
		}
		if os.IsNotExist(err) {
			if claimed, claimErr := proofcodec.JobClaimed(directory); claimErr != nil {
				return nil, claimErr
			} else if claimed {
				t.leaveExecutionWindow()
				for proofcodec.SupervisorAlive(directory) {
					receipt, err = editCheckReceipt(directory, request)
					if !os.IsNotExist(err) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if os.IsNotExist(err) {
					receipt, err = editCheckReceipt(directory, request)
				}
				if err != nil {
					return nil, fmt.Errorf("original edit check owner stopped without completion evidence: %w", err)
				}
				result, err := editCheckResult(index, directory, receipt)
				if err != nil {
					return nil, err
				}
				results = append(results, result)
				continue
			}
			source, err := t.workspaceDigest()
			if err != nil {
				return nil, err
			}
			if fact.CallID == "" {
				environment, err := executionEnvironmentDigest(request)
				if err != nil {
					return nil, err
				}
				if environment != jsondoc.Text(request["environment_digest"]) {
					return nil, fmt.Errorf("unfinished edit check environment differs from the original request")
				}
			}
			if source != jsondoc.Text(request["source_digest"]) {
				return nil, fmt.Errorf("unfinished edit check inputs differ from the original request")
			}
			if mutationError != "" {
				ensureEmptyStream(filepath.Join(directory, "stdout.log"))
				ensureEmptyStream(filepath.Join(directory, "stderr.log"))
				digest, err := jsondoc.CanonicalDigest(request)
				if err != nil {
					return nil, err
				}
				stdout, _ := fileProofOf(filepath.Join(directory, "stdout.log"))
				stderr, _ := fileProofOf(filepath.Join(directory, "stderr.log"))
				receipt = map[string]any{"exit_code": 127, "error": mutationError, "request_digest": digest, "streams": map[string]any{"stdout.log": stdout, "stderr.log": stderr}}
				if fact.CallID != "" {
					receipt["mutation_error"] = true
				}
				if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), receipt); err != nil {
					return nil, err
				}
			} else {
				receipt, err = func() (map[string]any, error) {
					signalled, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
					defer stop()
					if err := claimJob(directory, request); err != nil {
						return nil, err
					}
					t.leaveExecutionWindow()
					exit, err := executeRequest(directory, request, signalled.Done())
					if err != nil {
						return nil, err
					}
					return map[string]any{"exit_code": *exit.ExitCode, "error": *exit.ErrorText}, nil
				}()
				if err != nil {
					return nil, err
				}
			}
		} else if err != nil {
			return nil, err
		}
		result, err := editCheckResult(index, directory, receipt)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

func (t *nativeWorkspaceTools) relayEditCheck(ctx context.Context, fact nativeToolFact, edit, index int, directory string, request map[string]any) (map[string]any, error) {
	// A failed mutation never reached the source command, even when confirmed on disk.
	recorded, err := readJSONFile(filepath.Join(directory, "exit.json"))
	if err == nil && jsondoc.Get(recorded, "mutation_error") == true {
		return verifyEditCheckReceipt(directory, request, jsondoc.Object(recorded), false)
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if t.access.NativeEditCheck == nil {
		return nil, fmt.Errorf("native edit check requires the original source host")
	}
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		return nil, err
	}
	environment := make(map[string]string)
	for name, value := range jsondoc.Object(request["environment"]) {
		environment[name] = jsondoc.Text(value)
	}
	check := workflow.NativeEditCheck{Edit: edit, Check: index + 1, Argv: extractArgs(request["argv"]), Stdin: jsondoc.Text(request["stdin"]),
		Environment: environment, SourceDigest: jsondoc.Text(request["source_digest"]), RequestDigest: digest}
	result, issueErr := t.access.NativeEditCheck(fmt.Sprintf("%s:edit:%d:%d", fact.CallID, edit, check.Check), check)
	t.leaveExecutionWindow()
	body, err := waitNativeCommand(ctx, result, issueErr)
	if err != nil {
		return nil, err
	}
	value, err := jsondoc.Decode(body)
	if err != nil {
		return nil, err
	}
	return verifyEditCheckReceipt(directory, request, jsondoc.Object(value), true)
}

func editCheckResult(index int, directory string, receipt map[string]any) (map[string]any, error) {
	stdout, err := readEditCheckOutput(filepath.Join(directory, "stdout.log"))
	if err != nil {
		return nil, err
	}
	stderr, err := readEditCheckOutput(filepath.Join(directory, "stderr.log"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"check": index + 1, "exitCode": receipt["exit_code"], "error": receipt["error"], "stdout": string(stdout), "stderr": string(stderr)}, nil
}

func verifyEditCheckFacts(facts []nativeToolFact) error {
	for number, fact := range facts {
		if fact.Kind != "edit" {
			continue
		}
		checks, original, err := editFactChecks(fact)
		if err != nil {
			return err
		}
		for index, check := range checks {
			directory := editCheckDirectory(fact, number+1, index)
			value, err := readJSONFile(filepath.Join(directory, "request.json"))
			if err != nil {
				return err
			}
			request := jsondoc.Object(value)
			expected, err := editCheckRequest(fact, check, original)
			if err != nil {
				return err
			}
			if err := verifyEditCheckRequest(request, expected); err != nil {
				return err
			}
			if jsondoc.Text(request["source_digest"]) == "" || fact.CallID == "" && jsondoc.Text(request["environment_digest"]) == "" {
				return fmt.Errorf("edit check lacks original workspace/environment inputs")
			}
			receipt, err := editCheckReceipt(directory, request)
			if err != nil {
				return err
			}
			if fact.CallID == "" && jsondoc.Get(receipt, "environment_identity") != nil && !jsondoc.ValuesEqual(receipt["environment_identity"], request["environment_digest"]) {
				return fmt.Errorf("edit check environment differs from its actual execution")
			}
		}
	}
	return nil
}

func verifyEditCheckRequest(request, expected map[string]any) error {
	for field, value := range expected {
		if !jsondoc.ValuesEqual(request[field], value) {
			return fmt.Errorf("edit check %s differs from its original issued mutation", field)
		}
	}
	return nil
}

// Check receipts bind the complete streams; tool responses include a bounded preview.
func readEditCheckOutput(path string) ([]byte, error) {
	const preview = 16 * 1024
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, preview+1))
	if err != nil {
		return nil, err
	}
	if len(body) > preview {
		body = append(body[:preview], []byte("\n[output truncated; complete stream retained in check evidence]")...)
	}
	return body, nil
}
