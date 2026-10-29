package main

import (
	"os"
	"os/signal"
	"syscall"

	"formal-gates/internal/cli"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/harness"
	"formal-gates/internal/validate"
)

func main() {
	facade.ResolveInstallation = validate.ResolveRunInstallation
	facade.NativeSourceVerifier = harness.NativeResultEvidence
	facade.NativeStartVerifier = harness.NativeStartEvidence
	facade.NativeJobAlive = harness.NativeJobAlive
	facade.NativeJobStopped = harness.NativeJobStopped
	if len(os.Args) > 1 && os.Args[1] == "harness" {
		if len(os.Args) > 2 && os.Args[2] == "supervise" {
			// The supervisor CLI owns cancellation signals until os.Exit.
			signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM, os.Interrupt)
		}
		services := harness.ExecutionServices{Admit: facade.AdmitExecution, AdmitWorkspace: facade.AdmitWorkspaceExecution, ClaimMessage: facade.PendingNativeMessage, ReceiptMessage: facade.RecordNativeMessage, EvidenceWindow: facade.WorkerEvidenceWindow}
		os.Exit(harness.RunCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, services))
	}
	code := cli.Run("formal-gates", os.Args[1:], cli.IO{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
	if code != 0 {
		os.Exit(code)
	}
}
