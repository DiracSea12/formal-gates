package vcs

import (
	"fmt"
	"slices"
)

// PromotionObservation preserves the exact native prefix consumed by promotion.
type PromotionObservation struct {
	Head               string   `json:"head"`
	Tree               string   `json:"tree"`
	PendingFingerprint string   `json:"pendingFingerprint,omitempty"`
	IndexTree          string   `json:"indexTree"`
	Changes            []Change `json:"changes,omitempty"`
	Clean              bool     `json:"clean"`
	StagedOnly         bool     `json:"stagedOnly"`
}

// PromotionPlan carries immutable inputs and the owner's exact pending-document allowance.
type PromotionPlan struct {
	Source, SourceDigest, TargetBase, Message string
	TargetStart                               PromotionObservation
	SupersedesActionID                        string
	PreserveHistory                           bool
	// AllowUnstaged must resolve the owner's pending-document allowance.
	AllowUnstaged func() (bool, error)
}

func (native *Provider) ObservePromotion() (PromotionObservation, error) {
	var o PromotionObservation
	head, err := native.Resolve()
	if err != nil {
		return o, err
	}
	o.Head = head
	if o.Tree, err = native.TreeDigest(head); err != nil {
		return o, err
	}

	pending, err := native.Pending(head, "")
	if err != nil {
		return o, err
	}
	if native.name == "git" {
		o.IndexTree = pending.Fingerprint
	} else {
		o.PendingFingerprint = pending.Fingerprint
	}
	o.Changes, o.Clean, o.StagedOnly = pending.Changes, pending.Clean, pending.Tracked

	return o, err
}

// PromotionPrefix accepts only the signed initial state or exact native
// prefixes whose entries and organization are explained by this responsibility.
func (v *Provider) PromotionPrefix(p PromotionPlan) (PromotionObservation, error) {
	o, err := v.ObservePromotion()
	if err != nil {
		return o, err
	}
	tree, err := v.TreeDigest(p.Source)
	if err != nil {
		return o, err
	}
	if tree != p.SourceDigest {
		return o, fmt.Errorf("candidate promotion source does not match the verified final candidate")
	}
	if err := v.IsAncestorOrEqual(p.TargetBase, o.Head); err != nil {
		return o, err
	}
	if v.name != "git" {
		pending, err := v.Pending(p.TargetStart.Head, p.Source)
		if err != nil {
			return o, err
		}
		if o.Head == p.TargetStart.Head {
			expected, err := v.Changes(p.TargetStart.Head, p.Source)
			if err != nil {
				return o, err
			}
			for _, change := range pending.Changes {
				if !slices.ContainsFunc(expected, func(e Change) bool { return e.Path == change.Path }) {
					return o, fmt.Errorf("promotion has an unexplained native change: %s", change.Path)
				}
			}
			if !pending.Clean && (!pending.Tracked || !pending.Prefix) {
				return o, fmt.Errorf("promotion has unopened or untracked changes")
			}
			return o, nil
		}
		message, err := v.Message(o.Head)
		if err != nil {
			return o, err
		}
		if message != p.Message || !o.Clean || o.Tree != p.SourceDigest {
			return o, fmt.Errorf("native promotion does not prove the issued operation")
		}
		return o, nil
	}

	// An immutable completed value is independent of the target's next input.
	// Only a remaining native prefix requires the current index and worktree.
	if o.Head == p.TargetStart.Head || o.Tree != p.SourceDigest {
		if !o.Clean && !o.StagedOnly {
			allowed, checkErr := p.AllowUnstaged()
			if checkErr != nil {
				return o, checkErr
			}
			if !allowed || o.Head != p.TargetStart.Head || o.IndexTree != p.TargetStart.IndexTree {
				return o, fmt.Errorf("candidate promotion cannot resume over changes it did not stage (unstaged or untracked)")
			}
		}
		if o.Head == p.TargetStart.Head {
			expected, err := v.Changes(p.TargetStart.IndexTree, p.Source)
			if err != nil {
				return o, err
			}
			actual, err := v.Changes(p.TargetStart.IndexTree, o.IndexTree)
			if err != nil {
				return o, err
			}
			for _, change := range actual {
				if !slices.Contains(expected, change) {
					return o, fmt.Errorf("promotion contains an unexplained staged change: %s", change.Path)
				}
			}
			return o, nil
		}
		if o.IndexTree != p.SourceDigest || o.Clean && o.Tree != p.SourceDigest {
			return o, fmt.Errorf("promotion target does not match the verified final candidate")
		}
	}
	if o.Head == p.TargetBase || o.Head == p.Source {
		return o, nil
	}
	message, err := v.Message(o.Head)
	if err != nil {
		return o, err
	}
	count, err := v.CommitCount(p.TargetBase, o.Head)
	if err != nil {
		return o, err
	}
	if message != p.Message {
		return o, fmt.Errorf("promotion target has no signed organization message")
	}
	if count != 1 {
		if err := v.IsAncestorOrEqual(p.TargetStart.Head, o.Head); err != nil {
			return o, err
		}
		delta, err := v.CommitCount(p.TargetStart.Head, o.Head)
		if err != nil {
			return o, err
		}
		if delta != 1 {
			return o, fmt.Errorf("promotion has an unexpected organization range")
		}
	}
	return o, nil
}

func (v *Provider) PromotionComplete(p PromotionPlan, o PromotionObservation) (bool, error) {
	if v.name != "git" {
		return o.Clean && o.Tree == p.SourceDigest, nil
	}
	if o.Tree != p.SourceDigest || o.Head == p.TargetStart.Head && !(o.Clean && o.IndexTree == p.SourceDigest) {
		return false, nil
	}
	return v.deliveryOrganized(p, o.Head)
}

// deliveryOrganized reports whether the delivery is one commit that says what
// it changes. Development commits carry the program's own step messages.
func (v *Provider) deliveryOrganized(p PromotionPlan, head string) (bool, error) {
	if p.PreserveHistory {
		return true, nil
	}
	count, err := v.CommitCount(p.TargetBase, head)
	if err != nil || count != 1 {
		return count == 0, err
	}
	message, err := v.Message(head)
	return message == p.Message, err
}

// AdvancePromotion materializes one verified full value and organizes its history.
// Each write uses the caller's admission window, including recovery writes.
func (v *Provider) AdvancePromotion(p PromotionPlan, o PromotionObservation, checkSource func() error, write func(func() error) error) (PromotionObservation, error) {
	if v.name == "git" && o.Head != p.TargetStart.Head && (o.IndexTree != p.SourceDigest || !o.Clean && !o.StagedOnly) {
		return o, fmt.Errorf("promotion remainder differs from its native prefix")
	}
	if v.name == "git" {
		if err := checkSource(); err != nil {
			return o, err
		}
	}

	if v.name == "git" && o.IndexTree != p.SourceDigest && o.Clean && o.Head == p.TargetBase && p.SupersedesActionID == "" && p.TargetStart.Head == p.TargetBase {
		if err := write(func() error { return v.FastForward(p.Source) }); err != nil {
			return o, err
		}
	} else if v.name != "git" || o.IndexTree != p.SourceDigest {
		base := p.TargetStart.Head
		if v.name == "git" {
			base = o.IndexTree
		}
		changes, err := v.Changes(base, p.Source)
		if err != nil {
			return o, err
		}
		paths := make([]string, 0, len(changes))
		for _, change := range changes {
			paths = append(paths, change.Path)
		}
		if err := write(func() error { return v.ApplyArtifact(p.Source, paths) }); err != nil {
			return o, err
		}
	}
	var err error
	o, err = v.ObservePromotion()
	if err != nil {
		return o, err
	}
	pending, err := v.Pending(p.TargetStart.Head, p.Source)
	if err != nil {
		return o, err
	}
	if !pending.Equal {
		return o, fmt.Errorf("promotion pending values differ from candidate")
	}
	if !o.Clean {
		if v.name == "git" && !o.StagedOnly {
			return o, fmt.Errorf("promotion has unstaged or untracked changes")
		}
		if err := write(func() error {
			if v.name == "git" && !p.PreserveHistory {
				return v.SquashToBase(p.TargetBase, p.Message, p.Source)
			}
			return v.Commit(p.Message, p.Source)
		}); err != nil {
			return o, err
		}
		o, err = v.ObservePromotion()
		if err != nil {
			return o, err
		}
	}
	if v.name == "git" {
		organized, err := v.deliveryOrganized(p, o.Head)
		if err != nil {
			return o, err
		}
		if !organized {
			if err := write(func() error { return v.SquashToBase(p.TargetBase, p.Message, p.Source) }); err != nil {
				return o, err
			}
			o, err = v.ObservePromotion()
			if err != nil {
				return o, err
			}
		}
	}
	complete, err := v.PromotionComplete(p, o)
	if err != nil {
		return o, err
	}
	if !complete || !o.Clean {
		return o, fmt.Errorf("promotion final native values are incomplete")
	}
	return o, nil
}
