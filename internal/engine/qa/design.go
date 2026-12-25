package qa

import (
	"fmt"
	"slices"
)

// QADesignChange names explicit removals and coverage replacements. Omitted
// content remains in the CaseSet manifest; this value carries no second state.
type QADesignChange struct {
	Replace           bool     `json:"replace,omitempty"`
	RemoveCases       []string `json:"removeCases,omitempty"`
	RemoveSharedSteps []string `json:"removeSharedSteps,omitempty"`
	CoveragePoints    []string `json:"coveragePoints,omitempty"`
}

// MergeQADesign applies an authored increment to the existing manifest.
// Progress is measured after retaining omitted items and resolving coverage.
func MergeQADesign(previous, delta AcceptanceManifest, change QADesignChange, baseline string) (AcceptanceManifest, error) {
	if change.Replace && (len(change.RemoveCases) > 0 || len(change.RemoveSharedSteps) > 0) {
		return AcceptanceManifest{}, fmt.Errorf("replacement cannot also remove individual QA entries")
	}
	base := previous
	base.Binding = delta.Binding
	if change.Replace {
		base = AcceptanceManifest{Binding: delta.Binding}
	}
	var err error
	base.Cases, err = mergeQAItems(base.Cases, delta.Cases, change.RemoveCases, func(item AcceptanceCase) string { return item.CaseID })
	if err != nil {
		return AcceptanceManifest{}, err
	}
	base.SharedSteps, err = mergeQAItems(base.SharedSteps, delta.SharedSteps, change.RemoveSharedSteps, func(item SharedStep) string { return item.ID })
	if err != nil {
		return AcceptanceManifest{}, err
	}
	base.Points, err = mergeQAItems(base.Points, delta.Points, nil, func(item AcceptancePoint) string { return item.PointID })
	if err != nil {
		return AcceptanceManifest{}, err
	}
	base.Sources = slices.Clone(base.Sources)
	for _, source := range delta.Sources {
		if !slices.Contains(base.Sources, source) {
			base.Sources = append(base.Sources, source)
		}
	}
	base.Edges = nil
	if !change.Replace {
		for _, edge := range previous.Edges {
			if !slices.Contains(change.RemoveCases, edge.CaseID) && !slices.Contains(change.CoveragePoints, edge.PointID) {
				base.Edges = append(base.Edges, edge)
			}
		}
	}
	for _, edge := range delta.Edges {
		if !slices.Contains(base.Edges, edge) {
			base.Edges = append(base.Edges, edge)
		}
	}
	if baseline != "" && baseline == base.DesignDigest() {
		return AcceptanceManifest{}, fmt.Errorf("QA increment has no substantive additions, modifications or removals. 请保留已有的有效操作，补充实际调用或增删改用例、共享步骤、覆盖关系后再提交。原样复用不会增加进度。")
	}
	return base, nil
}

// ScopedDesign retains edits to selected cases, their shared steps and explicit
// removals. Coverage and all other cases come from the approved baseline.
func ScopedDesign(approved, proposed AcceptanceManifest, affected []string, reviewed *ReviewResult) AcceptanceManifest {
	scoped := approved
	scoped.Binding = proposed.Binding
	scoped.Cases, scoped.SharedSteps, scoped.Edges = nil, nil, nil
	cases := make(map[string]AcceptanceCase, len(proposed.Cases))
	steps := make(map[string]SharedStep, len(proposed.SharedSteps))
	for _, item := range proposed.Cases {
		cases[item.CaseID] = item
	}
	for _, item := range proposed.SharedSteps {
		steps[item.ID] = item
	}
	editableSteps, retained := EditableSharedSteps(approved, affected, reviewed), map[string]bool{}
	for _, original := range approved.Cases {
		item := original
		if slices.Contains(affected, original.CaseID) {
			var present bool
			item, present = cases[original.CaseID]
			if !present {
				continue
			}
		}
		scoped.Cases = append(scoped.Cases, item)
		retained[item.CaseID] = true
	}
	for _, original := range approved.SharedSteps {
		item := original
		if editableSteps[item.ID] {
			var present bool
			item, present = steps[item.ID]
			if !present {
				continue
			}
		}
		scoped.SharedSteps = append(scoped.SharedSteps, item)
	}
	for _, edge := range approved.Edges {
		if retained[edge.CaseID] {
			scoped.Edges = append(scoped.Edges, edge)
		}
	}
	return scoped
}

// EditableSharedSteps preserves approved preparation and steps used by unselected cases.
func EditableSharedSteps(manifest AcceptanceManifest, affected []string, reviewed *ReviewResult) map[string]bool {
	editable, protected := map[string]bool{}, map[string]bool{}
	for _, item := range manifest.Cases {
		for _, step := range item.SharedSteps {
			if slices.Contains(affected, item.CaseID) {
				editable[step] = true
			} else {
				protected[step] = true
			}
		}
	}
	for step := range protected {
		delete(editable, step)
	}
	if reviewed != nil {
		for _, step := range reviewed.SharedStepDecisions {
			if step.Status == StatusPass {
				delete(editable, step.ID)
			}
		}
	}
	return editable
}

func mergeQAItems[T any](original, authored []T, removed []string, key func(T) string) ([]T, error) {
	items := slices.Clone(original)
	seen := map[string]bool{}
	for _, id := range removed {
		if seen[id] || !slices.ContainsFunc(original, func(item T) bool { return key(item) == id }) {
			return nil, fmt.Errorf("unknown or duplicate QA removal: %s", id)
		}
		seen[id] = true
	}
	for _, item := range authored {
		id := key(item)
		if id == "" || seen[id] {
			return nil, fmt.Errorf("duplicate or conflicting QA increment entry: %s", id)
		}
		seen[id] = true
		index := slices.IndexFunc(items, func(old T) bool { return key(old) == id })
		if index >= 0 {
			items[index] = item
		} else {
			items = append(items, item)
		}
	}
	return slices.DeleteFunc(items, func(item T) bool { return slices.Contains(removed, key(item)) }), nil
}

// Version identifies the complete case-set, including its original binding and edge order.
func (manifest AcceptanceManifest) Version() string {
	digest, _ := canonicalDigest(manifest)
	return digest
}

// SameCases compares the recorded case set apart from the requirement revision
// it is bound to, which owns the binding and the text of the points.
func (manifest AcceptanceManifest) SameCases(other AcceptanceManifest) bool {
	return manifest.SameDesign(other) && slices.Equal(manifest.Sources, other.Sources) &&
		slices.EqualFunc(manifest.Points, other.Points, func(a, b AcceptancePoint) bool { return a.PointID == b.PointID })
}

// SameDesign compares the authored case, shared instruction and edge content.
func (manifest AcceptanceManifest) SameDesign(other AcceptanceManifest) bool {
	return manifest.DesignDigest() == other.DesignDigest()
}

func (manifest AcceptanceManifest) DesignDigest() string {
	digest, _ := canonicalDigest(struct {
		Cases  []AcceptanceCase
		Shared []SharedStep
		Edges  []CoverageEdge
	}{append([]AcceptanceCase{}, manifest.Cases...), append([]SharedStep{}, manifest.SharedSteps...), append([]CoverageEdge{}, manifest.Edges...)})
	return digest
}
