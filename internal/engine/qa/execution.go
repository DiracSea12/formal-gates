package qa

import (
	"fmt"
	"maps"
	"slices"
)

// CaseIDs returns the approved execution set in stable order.
func (w ApprovedWhitelist) CaseIDs() []string {
	ids := make(map[string]struct{})
	for _, edge := range w.Entries {
		ids[edge.CaseID] = struct{}{}
	}
	return slices.Sorted(maps.Keys(ids))
}

// AffectedCases validates and normalizes one explicitly selected execution set.
func (w ApprovedWhitelist) AffectedCases(selected []string) ([]string, error) {
	approved := w.CaseIDs()
	ids := slices.Clone(selected)
	slices.Sort(ids)
	if len(ids) == 0 {
		return nil, fmt.Errorf("AFFECTED requires a nonempty approved subset")
	}
	for i, id := range ids {
		if !slices.Contains(approved, id) || i > 0 && ids[i-1] == id {
			return nil, fmt.Errorf("execution scope contains a duplicate or unapproved case: %s", id)
		}
	}
	return ids, nil
}

// SameCases compares the mode's recorded case sets.
func (c CoverageContract) SameCases(other CoverageContract, mode ReviewKind) bool {
	for _, first := range c.Manifests {
		if first.Binding.ReviewKind != mode {
			continue
		}
		for _, second := range other.Manifests {
			if second.Binding.ReviewKind == mode {
				return first.SameCases(second)
			}
		}
	}
	return false
}

// Matches reports whether the execution record belongs to the complete edge.
func (r ExecutionRecord) Matches(edge WhitelistEntry) bool {
	return r.ReviewKind == edge.ReviewKind && r.SourceID == edge.SourceID && r.PointID == edge.PointID && r.CaseID == edge.CaseID
}

// Inherited retains the original evidence fields and identifies the source of reuse.
func (r ExecutionRecord) Inherited(candidate, reason string) ExecutionRecord {
	r.Provenance, r.InheritedFromCandidate, r.ReuseEvidence = ProvenanceInherited, candidate, reason
	return r
}
