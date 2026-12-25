package harness

import (
	"encoding/json"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func harnessDependencies() app.Dependencies {
	return app.Dependencies{
		ResolveInstallation: testkit.FixtureInstallation[app.Admission],
		VerifyController:    VerifyController,
		NativeConfigRoot:    NativeConfigRoot,
		NativeUsageSource:   NativeUsageSource,
		NativeStartVerifier: VerifyNativeStart,
		WorkerTools:         WorkerToolDeclarations,
		NativeJobAlive:      NativeJobAlive,
		WorkerResultEvidence: func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
			return NativeWorkerResultEvidence(provider, directory, source, ExecutionServices{})
		},
	}
}

func referenceServices(ref host.Invocation) ExecutionServices {
	return ExecutionServices{Reference: func(string) (workflow.NativeHandle, error) {
		body, err := json.Marshal(ref)
		return workflow.NativeHandle{Provider: ref.Provider, Payload: body}, err
	}}
}
