package workflow

import developmentplan "formal-gates/internal/engine/plan"

func (s *State) workspaceDependencies() map[string][]string {
	_, plan, _ := s.confirmedDevelopmentPlan()
	if plan == nil {
		return nil
	}
	dependencies, _ := developmentplan.WorkspaceDependencies(plan)
	return dependencies
}

// SegmentedWorkspaces reports whether the confirmed plan has inter-workspace
// dependencies. Independent workspaces retain one atomic release frontier.
func (s *State) SegmentedWorkspaces() bool {
	for _, dependencies := range s.workspaceDependencies() {
		if len(dependencies) > 0 {
			return true
		}
	}
	return false
}
