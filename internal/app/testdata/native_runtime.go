package main

import (
	"fmt"
	"formal-gates/internal/installation"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"context"
	"formal-gates/internal/app"
	"formal-gates/internal/cli"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func applicationServices() (app.Dependencies, harness.ExecutionServices) {
	var services harness.ExecutionServices
	dependencies := app.Dependencies{
		ResolveInstallation:    testkit.FixtureInstallation[app.Admission],
		InstallCompletedRepair: installation.InstallCompletedRepair,
		NativeExecutionBinding: harness.NativeBinding,
		NativeConfigRoot:       harness.NativeConfigRoot,
		NativeJobAlive:         harness.NativeJobAlive,
		NativeStartVerifier:    harness.VerifyNativeStart,
		VerifyController:       harness.VerifyController,
		NativeUsageSource:      harness.NativeUsageSource,
		WorkerTools:            harness.WorkerToolDeclarations,
		WorkerResultEvidence: func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
			return harness.NativeWorkerResultEvidence(provider, directory, source, services)
		},
		VerifyExecutionObservation: func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
			return harness.VerifyExecutionObservation(operation, fact, caller, services)
		},
		PerformExecution: func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
			return harness.PerformExecution(ctx, operation, services)
		},
	}
	services = harness.ExecutionServices{
		Observed: dependencies.ExecutionObserved, TurnBoundary: dependencies.ExecutionTurnBoundary, Reference: dependencies.ExecutionReference, Context: dependencies.ExecutionContext,
		WorkspacePaths: dependencies.WorkerWorkspacePaths, RecordWrites: dependencies.RecordWorkerWrites,
		RecordToolWrite: dependencies.RecordWorkerToolWrite, AdmitWorkspace: dependencies.AdmitWorkspaceExecution,
		ClaimMessage: dependencies.PendingNativeMessage, Messages: dependencies.NativeTaskMessages, ReadMessage: dependencies.ReadNativeMessage,
		ReceiptMessage: dependencies.RecordNativeMessage, EvidenceWindow: dependencies.WorkerEvidenceWindow, Payload: dependencies.NativeMessagePayload,
	}
	return dependencies, services
}

func main() {
	dependencies, services := applicationServices()
	if len(os.Args) > 1 && os.Args[1] == "harness" {
		var finish func(int)
		if len(os.Args) > 3 && (os.Args[2] == "supervise" || os.Args[2] == "native") {
			executable, err := os.Executable()
			if err == nil {
				err = os.WriteFile(filepath.Join(os.Args[3], "fixture-"+os.Args[2]+"-launcher"), []byte(executable), 0600)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(91)
			}
			finish, err = originalSupervisorGate(os.Args[2], os.Args[3])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(91)
			}
		}
		if len(os.Args) > 3 && os.Args[2] == "supervise" {
			// The supervisor CLI owns cancellation signals until os.Exit.
			signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM, os.Interrupt)
		}
		code := harness.RunCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, services)
		if finish != nil {
			finish(code)
		}
		os.Exit(code)
	}
	code := cli.Run("formal-gates", os.Args[1:], cli.IO{
		Application: dependencies, Services: services,
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
	if code != 0 {
		os.Exit(code)
	}
}

func originalSupervisorGate(role, directory string) (func(int), error) {
	gate := os.Getenv("FORMAL_GATES_TEST_SUPERVISOR_GATE")
	if gate == "" {
		return nil, nil
	}
	original, err := os.ReadFile(filepath.Join(gate, "directory"))
	if err != nil || string(original) != directory {
		return nil, err
	}
	pid := strconv.Itoa(os.Getpid())
	if err := os.WriteFile(filepath.Join(gate, role+"-"+pid), original, 0600); err != nil || role != "supervise" {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(gate, "release")); !os.IsNotExist(err) {
			if err != nil {
				return nil, err
			}
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("original supervisor gate did not release")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return func(code int) {
		if err := os.WriteFile(filepath.Join(gate, "exit-"+pid), []byte(strconv.Itoa(code)), 0600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(91)
		}
	}, nil
}
