package workflow

const (
	FindingNew       = "NEW"
	FindingSameAs    = "SAME_AS"
	FindingDismissed = "DISMISSED"
	FindingDeferred  = "DEFERRED"
	// Case reviews only: another kind verifies it, or the confirmed text changes.
	FindingReassigned  = "REASSIGNED"
	FindingRequirement = "REQUIREMENT"
	// FindingReturned records a failed execution that was judged a fault of the
	// case and returned to its designer.
	FindingReturned = "RETURNED"
	ImpactInherit   = "INHERIT"
	ImpactRerun     = "RERUN"
)

// createsProblem reports a finding decision that opens the finding's own
// problem: NEW, or DEFERRED for a valid gate finding left unrepaired.
func createsProblem(decision string) bool {
	return decision == FindingNew || decision == FindingDeferred
}

// settlesPlace reports a ruling that ends the finding on a place of a case set
// without another design or another requirement.
func settlesPlace(decision string) bool {
	return decision != FindingNew && decision != FindingRequirement && decision != FindingReturned
}

func ImpactDecisions() []string {
	return []string{ImpactInherit, ImpactRerun}
}
