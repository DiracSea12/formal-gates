package review

import (
	"strings"
	"testing"
)

func TestFindingTitleContract(t *testing.T) {
	for _, title := range []string{"", " ", "first\nsecond", "first\rsecond", "first\u2028second", "first\u2029second"} {
		if err := ValidateFindingTitle(title); err == nil {
			t.Fatalf("accepted invalid title %q", title)
		}
	}
	if err := ValidateFindingTitle(strings.Repeat("题", 25)); err != nil {
		t.Fatal(err)
	}
}

func TestFindingDigestRetainsUntitledEvidenceIdentity(t *testing.T) {
	finding := Finding{Severity: "P2", Message: "Original untitled evidence"}
	original := digestValue(struct {
		Severity, SeverityRationale, Category, Requirement, NormalPath, ActualError, DeferralImpact, Message string
		Verification                                                                                         FindingVerification
		Locations                                                                                            []string
	}{finding.Severity, finding.SeverityRationale, finding.Category, finding.Requirement, finding.NormalPath, finding.ActualError, finding.DeferralImpact, finding.Message, finding.Verification, nil})
	if got := findingDigest(finding); got != original {
		t.Fatal("untitled evidence changed identity", got, original)
	}
	finding.Title = "Original concern"
	if findingDigest(finding) == original {
		t.Fatal("title is not bound to original finding")
	}
}
