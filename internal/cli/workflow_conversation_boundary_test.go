package cli

import (
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
)

func TestWorkflowBusinessChoicesRemainForConversation(t *testing.T) {
	for _, ask := range []facade.PendingAskFace{
		{Control: protocol.ControlSelectRoute},
		{Control: protocol.ControlConfirmTopology},
		{Control: protocol.ControlReviewRoundGrant},
		{Control: protocol.ControlRecovery},
		{Control: protocol.ControlAbort},
		{Control: protocol.ControlRequestRequirementChange},
		{Control: protocol.ControlValidation, Validation: &protocol.ValidationRequest{Kind: protocol.CheckFullTests}},
		{Control: protocol.ControlValidation, Validation: &protocol.ValidationRequest{Kind: "QA_REVIEW"}},
		{Control: protocol.ControlValidation, Validation: &protocol.ValidationRequest{Kind: "DISPOSE"}},
		{Control: protocol.ControlReset},
		{Control: protocol.ControlContinueNode, Continuation: &protocol.NodeContinuationPreview{To: protocol.BusinessNode{Kind: "product-review"}}},
		{Control: protocol.ControlContinueNode, Continuation: &protocol.NodeContinuationPreview{To: protocol.BusinessNode{Kind: "abort"}}},
	} {
		t.Run(string(ask.Control), func(t *testing.T) {
			forms := 0
			run := facade.Run{PendingAsks: []facade.PendingAskFace{ask}}
			changed, err := confirmWorkflowPendingAsk(IO{nativeForm: func(any) error { forms++; return nil }}, nil, "", run)
			if err != nil || changed || forms != 0 {
				t.Fatalf("conversation decision advanced or opened a form: changed=%t forms=%d error=%v", changed, forms, err)
			}
		})
	}
}

func TestWorkflowReviewDispositionRetainsItsUserInteraction(t *testing.T) {
	ask := facade.PendingAskFace{Control: protocol.ControlReviewFindingDecision}
	conversation, err := workflowAskAwaitsConversation(nil, facade.Run{}, ask)
	if err != nil || conversation {
		t.Fatalf("review disposition was routed to conversation: %v", err)
	}
}
