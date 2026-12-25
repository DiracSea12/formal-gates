package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"formal-gates/internal/app"
	"formal-gates/internal/cli"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func applicationServices(parents *harness.CodexParents) (app.Dependencies, harness.ExecutionServices) {
	var services harness.ExecutionServices
	dependencies := app.Dependencies{
		ResolveInstallation:    installation.ResolveRunInstallation,
		InstallCompletedRepair: installation.InstallCompletedRepair,
		NativeExecutionBinding: harness.NativeBinding,
		NativeConfigRoot:       harness.NativeConfigRoot,
		NativeJobAlive:         harness.NativeJobAlive,
		ExecutionParent:        parents.Open,
		ReleaseExecutionParent: parents.Release,
		ExecutionParentUsage:   harness.CodexParentUsage,
		DeliverExecution:       parents.Deliver,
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
			if operation.Parent != "" {
				return parents.Perform(ctx, operation)
			}
			return harness.PerformExecution(ctx, operation, services)
		},
	}
	services = harness.ExecutionServices{
		ResolveWorker:   dependencies.ResolveWorker,
		Observed:        dependencies.ExecutionObserved,
		TurnBoundary:    dependencies.ExecutionTurnBoundary,
		Reference:       dependencies.ExecutionReference,
		Context:         dependencies.ExecutionContext,
		WorkspacePaths:  dependencies.WorkerWorkspacePaths,
		RecordWrites:    dependencies.RecordWorkerWrites,
		RecordToolWrite: dependencies.RecordWorkerToolWrite,
		AdmitWorkspace:  dependencies.AdmitWorkspaceExecution,
		ClaimMessage:    dependencies.PendingNativeMessage,
		Messages:        dependencies.NativeTaskMessages,
		ReadMessage:     dependencies.ReadNativeMessage,
		ReceiptMessage:  dependencies.RecordNativeMessage,
		EvidenceWindow:  dependencies.WorkerEvidenceWindow,
		Payload:         dependencies.NativeMessagePayload,
	}
	parents.Services = services
	parents.Check = app.CheckDispatch
	return dependencies, services
}

func main() {
	os.Exit(run())
}

func run() int {
	parents := &harness.CodexParents{}
	defer parents.Close()
	dependencies, services := applicationServices(parents)
	if len(os.Args) > 1 && os.Args[1] == "harness" {
		if len(os.Args) > 2 && os.Args[2] == "supervise" {
			// The supervisor CLI owns cancellation signals until os.Exit.
			signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM, os.Interrupt)
		}
		return harness.RunCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, services)
	}
	return cli.Run("formal-gates", os.Args[1:], cli.IO{
		Application: dependencies, Services: services,
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
}
