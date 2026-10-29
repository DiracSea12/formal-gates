// Native business fixtures supply registry bindings directly. This executable
// exercises their real harness protocol independently of installation assembly.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/harness"
)

func main() {
	if len(os.Args) < 3 || os.Args[1] != "harness" {
		fmt.Fprintln(os.Stderr, "native fixture requires the original harness command")
		os.Exit(2)
	}
	facade.NativeSourceVerifier = harness.NativeResultEvidence
	facade.NativeStartVerifier = harness.NativeStartEvidence
	facade.NativeJobAlive = harness.NativeJobAlive
	facade.NativeJobStopped = harness.NativeJobStopped
	if os.Args[2] == "supervise" {
		signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM, os.Interrupt)
	}
	os.Exit(harness.RunCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, harness.ExecutionServices{
		Admit: facade.AdmitExecution, AdmitWorkspace: facade.AdmitWorkspaceExecution,
		ClaimMessage: facade.PendingNativeMessage, ReceiptMessage: facade.RecordNativeMessage,
	}))
}
