package prompts

import (
	"strings"
	"testing"
)

func TestPlanCapacityInstructionsReachBothActions(t *testing.T) {
	catalog, err := LoadPromptCatalog("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"start-readiness", "development-plan"} {
		action, found := catalog.Action(id)
		if !found {
			t.Fatal(id)
		}
		for _, text := range []string{"一次开发会话", "一次门审查", "能力或风险边界", "文件/行数和开发阶段都不是拆分理由", "草案只是起点", "contextCost"} {
			if !strings.Contains(action.Content, text) {
				t.Fatalf("%s missing %s", id, text)
			}
		}
		t.Log(id, "contains the shared capacity contract and action-specific split instructions")
	}
}
