package harness

import (
	"slices"
	"testing"

	"formal-gates/internal/engine/worker"
)

func TestHostWorkerOffersReadOnlySupplementaryMessagePages(t *testing.T) {
	tools := &nativeWorkspaceTools{readOnly: true, hostWorker: true, material: &worker.Material{}}
	if !slices.Contains(declaredWorkspaceActions(tools.workspaceDeclaration()), "message") {
		t.Fatal("the original host worker cannot select its supplementary text through managed workspace tools")
	}
}

func TestNativeSessionIsNotOfferedHostWorkerMessages(t *testing.T) {
	tools := &nativeWorkspaceTools{material: &worker.Material{}}
	declared := declaredWorkspaceActions(tools.workspaceDeclaration())
	for _, action := range []string{"message", "payload"} {
		if slices.Contains(declared, action) {
			t.Fatalf("a native session receives supplementary text in its prompt, yet is offered %s", action)
		}
	}
}
