package review

import "testing"

func TestDistinctResultsMayShareOneDispatch(t *testing.T) {
	set := NewSet()
	dispatch := Dispatch{ID: "original-dispatch", RequirementRevision: "original-requirement"}
	var err error
	set, _, err = RecordCandidate(set, "original-run", ProductReview, dispatch, Result{Status: "PASS", Message: "First original report"}, verifiedByOperator())
	if err != nil {
		t.Fatal(err)
	}
	set, _, err = RecordCandidate(set, "original-run", ProductReview, dispatch, Result{Status: "PASS", Message: "Different original report"}, verifiedByOperator())
	if err != nil {
		t.Fatal("dispatch identity alone unexpectedly became unique result identity", err)
	}
	series, _ := set.Series(ProductReview)
	if len(series.RawCandidates) != 2 || series.RawCandidates[0].DispatchID != series.RawCandidates[1].DispatchID || series.RawCandidates[0].ResultDigest == series.RawCandidates[1].ResultDigest {
		t.Fatal("fixture did not establish two original results on the same dispatch", series.RawCandidates)
	}
}
