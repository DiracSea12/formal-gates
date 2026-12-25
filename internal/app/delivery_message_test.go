package app

import (
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

// The first line stays short however many requirements a delivery carries, and
// the user finds the other titles below it.
func TestDeliveryMessageTellsWhatChanges(t *testing.T) {
	const identities = "\n\nformal-gates 流程：run-1\n改动前的版本：base\n通过验证的版本：source"
	for name, tc := range map[string]struct {
		titles []string
		want   string
	}{
		"one requirement":      {[]string{"按行转换文件"}, "按行转换文件" + identities},
		"several requirements": {[]string{"按行转换文件", "去掉重复标签", "写入失败时保留原文件"}, "按行转换文件（共 3 项）\n\n- 去掉重复标签\n- 写入失败时保留原文件" + identities},
	} {
		t.Run(name, func(t *testing.T) {
			var document requirement.FrozenRequirementProjection
			for _, title := range tc.titles {
				document.Requirements = append(document.Requirements, requirement.FrozenRequirement{Title: title})
			}
			state := &workflow.State{RunID: "run-1", BaseSnapshot: "base", Validation: &workflow.Validation{Document: document}}
			if got := deliveryMessage(state, "source"); got != tc.want {
				t.Fatalf("message = %q, want %q", got, tc.want)
			}
		})
	}
}
