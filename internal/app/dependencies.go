package app

import (
	"context"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// Dependencies binds one application's external capabilities. Command assembly
// supplies installation and native execution; no package-wide mutable binding
// determines another application's authority.
type Dependencies struct {
	VerifyController           func(host.Call, settings.Values) (bool, error)
	VerifyExecutionObservation func(workflow.ExecutionOperation, workflow.ExecutionObservation, host.Call) (workflow.ExecutionObservation, error)
	WorkerResultEvidence       func(string, string, map[string]any) (worker.ResultSource, error)
	ResolveInstallation        func(Admission) (Admission, vcs.RuntimeFiles, error)
	InstallCompletedRepair     func(context.Context, string, Run) (*RepairBinding, error)
	NativeUsageSource          func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error)
	NativeExecutionBinding     func(string, settings.Values) (map[string]any, error)
	NativeConfigRoot           func(string, settings.Values) (string, error)
	NativeVCSRunner            func(root string) vcs.Runner
	NativeStartVerifier        func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error)
	NativeJobAlive             func(string) bool
	WorkerTools                func(request []byte, material worker.Material) (string, error)
	ExecutionParent            func(ctx context.Context, root, stateDir string, choice settings.ExecutionChoice, previous string, binding func() (map[string]any, error)) (string, error)
	ReleaseExecutionParent     func(stateDir string)
	ExecutionParentUsage       func(read, readShared func(string) ([]byte, error)) func(directory, parent, requestDigest string) (host.Usage, error)
	PerformExecution           func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error)
	DeliverExecution           func(context.Context, workflow.ExecutionOperation, func(workflow.ExecutionObservation) error) error
}

func (f *Application) Dependencies() Dependencies { return f.dependencies }

func (dependencies Dependencies) vcsRunner(root string) vcs.Runner {
	if dependencies.NativeVCSRunner == nil {
		return nil
	}
	return dependencies.NativeVCSRunner(root)
}

func (dependencies Dependencies) nativeVCSProvider(root, name string) *vcs.Provider {
	return vcs.NewNative(root, name, dependencies.vcsRunner(root))
}

func (f *Application) Root() string { return f.root }

func (f *Application) RunID() string { return f.runID }

func (f *Application) InstallationGeneration() uint64 { return f.admission.Generation }
