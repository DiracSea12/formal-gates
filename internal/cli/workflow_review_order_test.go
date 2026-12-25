package cli

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
)

func TestReviewFormUsesAcknowledgedSourcesWithoutReadingConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	streams := reviewPresentedCaller(t, run)
	streams.replyRoot = root
	streams.nativeControl = func(context.Context, any) (json.RawMessage, error) {
		t.Fatal("group disposition read host conversation")
		return nil, nil
	}
	stop := errors.New("capture without submitting")
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		fields := form.RequestedSchema["properties"].(map[string]any)
		if len(fields) != 3 || len(form.Questions) != 0 || len(form.RequestedSchema["required"].([]string)) != 0 {
			t.Fatal("group must offer one item for each finding and a shared note", form)
		}
		return stop
	}
	displayReviewFixture(t, &streams, f, run)
	changed, err := confirmPendingWorkflowDecisions(streams, f, run)
	after, showErr := f.Show()
	if changed || !errors.Is(err, stop) || forms != 1 || showErr != nil || after.Revision != run.Revision || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) {
		t.Fatal("form capture changed the original group", changed, forms, err, showErr)
	}
}
