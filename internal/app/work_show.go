package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/workflow"
)

const WorkShow = "SHOW"

func (run Run) ShowWork(marker, receipt string) (WorkItem, bool) {
	work := run.workItem(WorkShow, marker)
	return work, work.Item == receipt
}

// A reply receipt can be consumed without waiting for a new interaction.
func (f *Application) ReplyDeliveryDigest(item string) (string, bool) {
	run := Run{RunID: f.RunID()}
	return strings.CutPrefix(item, run.workItem(WorkShow, "reply:").Item)
}

func (run Run) ReplyDelivery(digest string) WorkItem {
	return run.workItem(WorkShow, "reply:"+digest)
}

// A suggested change belongs to the original finding, independently of
// other decisions offered alongside it. It never supplies a user choice.
func (f *Application) FindingSuggestion(preview ControlCandidate, item, fix string) (string, WorkItem, error) {
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return "", WorkItem{}, err
	}
	defer unlock()
	digest := preview.DecisionEffectDigest()
	work, matches := preview.Run.ShowWork(digest, item)
	existing, err := f.originalControlCandidates(preview.Run, func(saved ControlCandidate) bool {
		return saved.SuggestedChange != "" && saved.DecisionEffectDigest() == digest
	}, false)
	if err != nil {
		return "", work, err
	}
	if len(existing) > 0 {
		return existing[0].SuggestedChange, work, nil
	}
	if !matches || strings.TrimSpace(fix) == "" {
		return "", work, nil
	}
	preview.SuggestedChange = strings.TrimSpace(fix)
	return preview.SuggestedChange, work, f.SaveWorkCandidate(preview)
}

// rulingShow names judgments that one submission recorded, which the
// conversation shows once without waiting for an answer.
func (run Run) rulingShow() WorkItem {
	return run.workItem(WorkShow, fmt.Sprintf("ruling:%d", run.Review.UntoldRulings[0].Ruling.Revision))
}

func (f *Application) rulingReceipt(ruled workflow.RuledCase) string {
	return filepath.Join(f.root, EngineNamespace, f.runID, "native", "rulings-presented", fmt.Sprintf("payload-%d", ruled.Ruling.Revision))
}

func (f *Application) untoldRulings(ruled []workflow.RuledCase) []workflow.RuledCase {
	first := slices.IndexFunc(ruled, func(ruled workflow.RuledCase) bool {
		_, err := os.Stat(f.rulingReceipt(ruled))
		return os.IsNotExist(err)
	})
	if first < 0 {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(ruled), func(value workflow.RuledCase) bool { return value.Ruling.Revision != ruled[first].Ruling.Revision })
}

// AcknowledgeRulings records that the conversation showed the judgments.
func (f *Application) AcknowledgeRulings(item string) (bool, error) {
	run, err := f.Show()
	if err != nil || len(run.Review.UntoldRulings) == 0 || run.rulingShow().Item != item {
		return false, err
	}
	path := f.rulingReceipt(run.Review.UntoldRulings[0])
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return true, err
	}
	return true, WriteOriginalPayload(path, []byte(item), false)
}
