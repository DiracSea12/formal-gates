package workflow

import (
	"fmt"
	"slices"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/requirement"
)

// CoverageInventory registers only confirmed solution obligations and links.
// Product REQ/AC facts are always derived from the confirmed requirement text.
type CoverageInventory struct {
	Sources      []qa.RequiredSource          `json:"sources,omitempty"`
	Points       []qa.AcceptancePoint         `json:"points,omitempty"`
	Links        []SourcePoint                `json:"links,omitempty"`
	Alternatives []qa.AlternativeVerification `json:"alternatives,omitempty"`
}
type SourcePoint = requirement.SourcePoint

func (s *State) confirmedCoverage() *CoverageInventory {
	for i := len(s.RequirementRevisions) - 1; i >= 0; i-- {
		if v := s.RequirementRevisions[i].Coverage; v != nil && (s.SliceChild == nil || i > 0) {
			return v
		}
	}
	if s.SliceChild != nil {
		return s.SliceChild.Coverage
	}
	if s.IntakeConfirmationReceipt != nil {
		return s.IntakeConfirmationReceipt.Coverage
	}
	return nil
}
func (s *State) coveragePoints() ([]qa.AcceptancePoint, []SourcePoint) {
	finite, links := s.requirementPoints()
	points := make([]qa.AcceptancePoint, len(finite))
	for i, point := range finite {
		points[i] = qa.AcceptancePoint{PointID: point.ID, ObservableBehavior: point.Text, Oracle: point.Oracle}
	}
	return points, links
}

func (s *State) validateConfirmedCoverage() error {
	if inventory := s.confirmedCoverage(); inventory != nil {
		for _, source := range inventory.Sources {
			if source.Category != qa.SolutionConstraint {
				return validationError("extra source inventory cannot replace product REQ facts")
			}
		}
	}
	c := s.coverageContract(nil)
	if err := qa.ValidateRequiredSources(c.RequiredSources); err != nil {
		return validationReject(err)
	}
	points, links := s.coveragePoints()
	seen := map[string]bool{}
	sources := map[string]bool{}
	for _, src := range c.RequiredSources.Sources {
		sources[src.SourceID] = src.Applicability == qa.QAApplicability
	}
	for _, p := range points {
		if seen[p.PointID] || p.PointID == "" || p.ObservableBehavior == "" || p.Oracle == "" {
			return validationError("confirmed point is duplicate or incomplete")
		}
		seen[p.PointID] = true
	}
	linked := map[string]bool{}
	covered := map[string]bool{}
	for _, link := range links {
		key := link.SourceID + "/" + link.PointID
		if linked[key] || !seen[link.PointID] || !sources[link.SourceID] {
			return validationError("confirmed source-point link is duplicate, unknown or non-QA")
		}
		linked[key] = true
		covered[link.PointID] = true
	}
	for id := range seen {
		if !covered[id] {
			return validationError("confirmed point has no source: " + id)
		}
	}
	return nil
}

// validateCoverageRelations checks the selected modes' union against the
// confirmed obligations; each mode may provide only part of that coverage.
func (s *State) validateCoverageRelations() error {
	kinds := s.validationKinds()
	if s.Validation == nil || len(kinds) == 0 {
		return nil
	}
	return s.validateManifestRelations(s.coverageManifests(kinds))
}

func (s *State) validateManifestRelations(manifests []qa.AcceptanceManifest) error {
	covered := map[SourcePoint]bool{}
	for _, manifest := range manifests {
		for _, edge := range manifest.Edges {
			covered[SourcePoint{SourceID: edge.SourceID, PointID: edge.PointID}] = true
		}
	}
	_, links := s.coveragePoints()
	for _, link := range links {
		if !covered[link] {
			return fmt.Errorf("confirmed relation %s/%s has no case in selected manifests", link.SourceID, link.PointID)
		}
	}
	return nil
}

// A partial revision cannot remap other cases. With all cases open,
// only this mode's own confirmed relations determine its design scope.
func (s *State) needsCoverageDesign(mode qa.ReviewKind, set *CaseSet) bool {
	m := set.Manifest
	relations, err := s.validateDesignManifest(mode, m, false)
	if err != nil {
		return true
	}
	for _, item := range m.Cases {
		if !slices.Contains(set.AffectedCases, item.CaseID) {
			return false
		}
	}
	for link, covered := range relations {
		if covered || !slices.Contains(m.Sources, link.SourceID) {
			continue
		}
		if slices.ContainsFunc(m.Points, func(point qa.AcceptancePoint) bool { return point.PointID == link.PointID }) {
			return true
		}
	}
	return false
}
