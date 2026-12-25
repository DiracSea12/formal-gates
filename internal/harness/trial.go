package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	proofcodec "formal-gates/internal/harness/proof"
)

// trials runs the named cases in turn in the review's own copy of the source.
// Its records support the review alone; execution runs every operation again.
func (t *nativeWorkspaceTools) trials(ctx context.Context, requests []worker.TrialRequest) (any, error) {
	input := t.material.Input
	resource := input.Validation.Workspace
	native := vcs.NewNative(resource.Path, input.VCS, nil).WithRuntimeFiles(t.runtimeFiles).At(resource.Path, resource.Handle)
	// An execution directory is native/<action>/<execution> in its run.
	run := filepath.Dir(filepath.Dir(filepath.Dir(t.directory)))
	entries, err := native.WorkspaceEntries()
	if err != nil {
		return nil, err
	}
	t.leaveExecutionWindow()
	replies := []any{}
	for _, request := range requests {
		steps, err := request.Steps(input.Validation.Manifest)
		if err != nil {
			replies = append(replies, map[string]any{"case": request.Case, "error": err.Error()})
			continue
		}
		directory, err := qa.NewTrialDirectory(run)
		if err != nil {
			return nil, err
		}
		record := worker.Trial{Case: input.Validation.Manifest.Cases[request.Case-1].CaseID}
		record.Operations, err = t.runTrial(ctx, native, directory, steps)
		if err != nil {
			return nil, err
		}
		if err := native.Discard(resource.Identity, entries); err != nil {
			return nil, err
		}
		body, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		number, err := t.publish(nativeToolFact{Kind: worker.TrialFact, Content: body})
		if err != nil {
			return nil, err
		}
		replies = append(replies, map[string]any{"case": request.Case, "trial": number, "operations": record.Operations})
	}
	return replies, t.enterExecutionWindow()
}

func (t *nativeWorkspaceTools) runTrial(ctx context.Context, native *vcs.Provider, directory string, steps []worker.TrialStep) ([]worker.TrialOperation, error) {
	var operations []worker.TrialOperation
	for index, step := range steps {
		environment := map[string]string{"FORMAL_GATES_WORKSPACE": t.workspace}
		if step.Fresh {
			environment = qa.CaseEnvironment(t.workspace, directory)
			if err := qa.CreateCaseDirectories(environment); err != nil {
				return nil, err
			}
		}
		job := map[string]any{"kind": confinedCommandKind, "argv": step.Argv, "cwd": filepath.Join(t.workspace, step.Directory), "stdin": step.Stdin, "environment": environment}
		if t.confinement != nil {
			job["confinement"] = t.confinement
		}
		folder := filepath.Join(directory, fmt.Sprint(index+1))
		if err := os.Mkdir(folder, 0700); err != nil {
			return nil, err
		}
		result, err := runOwnedJob(ctx, folder, job, readTrialOutput)
		if err != nil {
			return nil, err
		}
		changed, err := native.ChangedSources(t.material.Input.Validation.Workspace.Identity)
		if err != nil {
			return nil, err
		}
		operation := worker.TrialOperation{JobResult: result, ChangedSources: changed}
		if step.Written {
			operation.Argv, operation.Stdin = step.Argv, step.Stdin
		}
		operations = append(operations, operation)
		if len(changed) != 0 || step.Preparation && result.ExitCode != 0 {
			break
		}
	}
	return operations, nil
}

func readTrialOutput(path string) ([]byte, error) {
	body, err := os.ReadFile(path)
	return []byte(qa.TrialOutput(string(body))), err
}

// runOwnedJob claims and runs one job of this service and reads its receipt.
func runOwnedJob(ctx context.Context, directory string, job map[string]any, output func(string) ([]byte, error)) (worker.JobResult, error) {
	body, err := proofcodec.CanonicalBody(job)
	if err != nil {
		return worker.JobResult{}, err
	}
	value, err := decodeNativeJSON(body)
	if err != nil {
		return worker.JobResult{}, err
	}
	request := objectOrEmpty(value)
	if err := writeAtomicJSON(filepath.Join(directory, "request.json"), request); err != nil {
		return worker.JobResult{}, err
	}
	if err := claimJob(directory, request); err != nil {
		return worker.JobResult{}, err
	}
	exit, err := executeRequest(directory, request, ctx.Done())
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return worker.JobResult{}, err
	}
	stdout, err := output(filepath.Join(directory, "stdout.log"))
	if err != nil {
		return worker.JobResult{}, err
	}
	stderr, err := output(filepath.Join(directory, "stderr.log"))
	if err != nil {
		return worker.JobResult{}, err
	}
	return worker.JobResult{ExitCode: *exit.ExitCode, Error: *exit.ErrorText, Stdout: string(stdout), Stderr: string(stderr)}, nil
}
