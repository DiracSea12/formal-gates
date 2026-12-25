package app

import (
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"testing"
)

func TestReadinessRedoMaterialIncludesRemovedSources(t *testing.T) {
	originals := map[workflow.WorkerMaterial]worker.Material{{ActionID: "previous"}: {Input: workflow.WorkerInput{Materials: []workflow.IntakeMaterial{{Path: "removed.md", Content: "original source\n"}, {Path: "kept.md", Content: "stable\n"}}}}}
	changes, err := redoMaterial(originals, "previous", []workflow.IntakeMaterial{{Path: "kept.md", Content: "stable\n"}})
	if err != nil || len(changes) != 1 || changes[0].Path != "removed.md" || len(changes[0].Hunks) != 1 || len(changes[0].Hunks[0].Removed) != 1 || changes[0].Hunks[0].Removed[0] != "original source\n" {
		t.Fatalf("removed source disappeared from redo material: %+v %v", changes, err)
	}
}
