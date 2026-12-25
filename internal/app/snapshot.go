package app

import (
	"fmt"
	"formal-gates/internal/engine/workflow"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/vcs"
)

// terminalSnapshotGuard 是 COMPLETE 终态发布段的身份边界，单一规则：
// sealDelivered 已验证的交付身份（head==PromotedSnapshot）贯穿 seal 窗口与发布
// 窗口——发布前 resolve 必须仍等于该晋升身份（窗口内漂移即错、摘要不落盘），
// 返回的 guard 在终态发布（摘要落盘）后调用，核对发布段内身份未移动。
// guard 不持第二套判据：交付内容与历
// 史形状的核验统一由 verifyDelivered 单点持有。无 provider＝明确报错，不静默跳
// 过校验。
func (f *Application) terminalSnapshotGuard(run Run) (func() error, error) {
	if run.Status != "COMPLETE" {
		return func() error { return nil }, nil
	}
	if f.vcs == nil {
		return nil, fmt.Errorf("engine terminal: run %q has no native VCS provider for snapshot verification", f.runID)
	}
	head, err := f.vcs.Resolve()
	if err != nil {
		return nil, err
	}
	if head != run.PromotedSnapshot {
		return nil, fmt.Errorf("engine terminal: native VCS identity %s does not match the promoted snapshot %s", head, run.PromotedSnapshot)
	}
	return func() error {
		after, err := f.vcs.Resolve()
		if err != nil {
			return err
		}
		if after != head {
			return fmt.Errorf("native VCS identity moved during terminal publication")
		}
		return nil
	}, nil
}

// promotionLockDescription 是晋升执行窗互斥锁的用途描述（锁诊断用）。
const promotionLockDescription = "candidate promotion window"

// promotionLockPath 是晋升执行窗互斥锁（等待式文件锁）的路径：放在 run 状态
// 目录内（.gates/engine/ 属 porcelain 的运行期未跟踪排除清单，锁文件不污染
// 就绪检查）。Drive 的原生执行与观察共用此窗口；公开新事件的
// 接纳在同一把锁上等待至窗口关闭（等待式文件锁本
// 体：持锁冲突时阻塞、由内核在持锁释放时唤醒的等待者，与 owner 区间串行使
// 用同款原语）。
func (f *Application) promotionLockPath() string {
	return filepath.Join(f.stateDir, "promotion.lock")
}

// acquireNativeWindow observes the original installation binding before waiting.
// Every actual write rechecks it under the registry lock in Admission.acquire.
func (f *Application) acquireNativeWindow() (func(), error) {
	if err := verifyAdmissionSnapshot(f.admission); err != nil {
		return nil, err
	}
	return coordination.AcquireExistingPathWaiting(f.promotionLockPath(), promotionLockDescription)
}

// prepareCandidate completes the signed native effect for the current FULL
// candidate. Observation and execution use the same handler as Drive recovery.
func (f *Application) prepareCandidate() (string, error) {
	snap, err := f.engine.Load()
	if err != nil {
		return "", err
	}
	s := snap.State
	if err := s.AdmitPromotion(f.definition); err != nil {
		return "", err
	}
	if s.DeliveryComplete(f.definition) {
		head, _, err := f.verifyDelivered()
		return head, err
	}
	source := s.Validation.Waves[len(s.Validation.Waves)-1].Candidate
	intent, pending := s.PromotionIntent()
	if pending {
		var old workflow.CandidateParameters
		if err := decodeNativeParams(intent, &old); err != nil {
			return "", err
		}
		if old.Promotion.Source != source.Identity || old.Promotion.SourceDigest != source.Digest || len(s.HostActionFailures[intent.ActionID]) != 0 {
			result, complete, err := f.nativeEvidence(s, intent, false)
			if err != nil {
				return "", err
			}
			if complete {
				if err := f.engine.RecordCandidatePromotion(intent.ActionID, *result.Candidate.Promotion, result.observation); err != nil {
					return "", err
				}
				return f.prepareCandidate()
			}
			if _, err := f.promotionPrefix(s, *old.Promotion); err != nil {
				return "", err
			}
			pending = false
		}
	}
	if !pending {
		native, err := f.deliveryWorkspace(s)
		if err != nil {
			return "", err
		}
		if err := f.admission.write(func() error { return native.PrepareSnapshot(source.Identity) }); err != nil {
			return "", err
		}
		read := f.observePromotion
		observed, err := observeNativePrefix(native)
		if err != nil {
			return "", err
		}
		p := workflow.PromotionParameters{Source: source.Identity, SourceDigest: source.Digest, TargetRoot: native.Root(), TargetBase: s.BaseSnapshot, TargetStart: observed, Message: deliveryMessage(s, source.Identity)}
		if intent.ActionID != "" {
			p.SupersedesActionID = intent.ActionID
		} else {
			expected := s.AcceptedNativeSnapshot()
			if observed.Head != expected {
				return "", fmt.Errorf("promotion target drifted from its accepted delivery %s to %s", expected, observed.Head)
			}
			if !observed.Clean {
				allowed, checkErr := confirmedRequirementTarget(s, source.Identity, native)
				if checkErr != nil {
					return "", checkErr
				}
				if !allowed {
					return "", native.VerifyReady()
				}
				observed.Changes, err = native.Changes(observed.Head, "")
				if err != nil {
					return "", err
				}
				p.TargetStart = observed
				read = func() (workflow.PromotionObservation, error) {
					current, err := f.observePromotion()
					if err != nil {
						return current, err
					}
					current.Changes, err = native.Changes(current.Head, "")
					return current, err
				}
			}
		}
		for _, r := range s.NativeResources {
			if r.Role == "candidate" && r.Identity == source.Identity && r.Status == "READY" && !s.ResourceCleanupPending(r.ID) {
				p.SourceWorkspace = r.ID
				break
			}
		}
		if s.NativeRoot != "" && p.SourceWorkspace == "" {
			return "", fmt.Errorf("candidate promotion requires its registered source workspace")
		}
		if err := f.engine.OpenPromotion(p, f.promotionObservation(p.TargetStart, read)); err != nil {
			return "", err
		}
		snap, err = f.engine.Load()
		if err != nil {
			return "", err
		}
		s = snap.State
		intent, pending = s.PromotionIntent()
	}
	if !pending {
		return "", fmt.Errorf("candidate promotion has no signed intent")
	}
	if !s.NativeActionCurrent(intent, f.definition) {
		return "", fmt.Errorf("candidate promotion is not current")
	}
	result, complete, err := f.nativeEvidence(s, intent, s.NativeActionWritable(intent, f.definition))
	if err != nil {
		return "", err
	}
	if !complete {
		return "", fmt.Errorf("candidate promotion remains incomplete")
	}
	proof := *result.Candidate.Promotion
	if err := f.engine.RecordCandidatePromotion(intent.ActionID, proof, result.observation); err != nil {
		return "", err
	}
	return proof.Final, nil
}

// commitMessage says what a commit of the program changes, then names it: the
// user can look the commit up and an interrupted operation finds its own.
func commitMessage(titles []string, identity string) string {
	text := titles[0]
	if len(titles) > 1 {
		text += fmt.Sprintf("（共 %d 项）\n", len(titles))
		for _, title := range titles[1:] {
			text += "\n- " + title
		}
	}
	return text + "\n\n" + identity
}

// deliveryMessage carries the titles of the confirmed requirement, the run and
// the two versions the delivery lies between.
func deliveryMessage(s *workflow.State, source string) string {
	var titles []string
	for _, requirement := range s.Validation.Document.Requirements {
		titles = append(titles, requirement.Title)
	}
	return commitMessage(titles, fmt.Sprintf("formal-gates 流程：%s\n改动前的版本：%s\n通过验证的版本：%s", s.RunID, vcs.Revision(s.BaseSnapshot), vcs.Revision(source)))
}

// candidateMessage carries what the plan promises from the frozen batches. A
// repair answers findings and has no such promise; a freeze of no developer's
// work holds the tests and cases of the run.
func candidateMessage(s *workflow.State, p workflow.CandidateParameters, operation string) string {
	development := p.Stage == "DEVELOPMENT" || p.Stage == "CHECK_SOURCE"
	if !development || len(p.SourceTasks) == 0 {
		return commitMessage([]string{"整理本次改动的测试和用例"}, operation)
	}
	titles := s.PlannedDeliverables(p.SourceTasks)
	if len(titles) == 0 {
		titles = []string{"修复检查发现的问题"}
	}
	return commitMessage(titles, operation)
}

func (f *Application) observePromotion() (workflow.PromotionObservation, error) {
	snap, err := f.engine.Load()
	if err != nil {
		return workflow.PromotionObservation{}, err
	}
	native, err := f.deliveryWorkspace(snap.State)
	if err != nil {
		return workflow.PromotionObservation{}, err
	}
	return observeNativePrefix(native)
}

func observeNativePrefix(native *vcs.Provider) (workflow.PromotionObservation, error) {
	o, err := native.ObservePromotion()
	return workflow.PromotionObservation(o), err
}

func promotionPlan(s *workflow.State, p workflow.PromotionParameters, native *vcs.Provider) vcs.PromotionPlan {
	return vcs.PromotionPlan{Source: p.Source, SourceDigest: p.SourceDigest, TargetBase: p.TargetBase, Message: p.Message, TargetStart: vcs.PromotionObservation(p.TargetStart), SupersedesActionID: p.SupersedesActionID, PreserveHistory: s.SliceChild != nil, AllowUnstaged: func() (bool, error) {
		return confirmedRequirementTarget(s, p.Source, native)
	}}
}

func (f *Application) promotionPrefix(s *workflow.State, p workflow.PromotionParameters) (workflow.PromotionObservation, error) {
	native, err := f.deliveryWorkspace(s)
	if err != nil {
		return workflow.PromotionObservation{}, err
	}
	o, err := native.PromotionPrefix(promotionPlan(s, p, native))
	return workflow.PromotionObservation(o), err
}

func (f *Application) promotionEvidence(s *workflow.State, intent workflow.HostActionIntent, mayWrite bool, invoked *bool) (nativeResult, bool, error) {
	var params workflow.CandidateParameters
	if err := decodeNativeParams(intent, &params); err != nil {
		return nativeResult{}, false, err
	}
	return f.promoteCandidate(s, intent, params, mayWrite, invoked)
}

func (f *Application) promoteCandidate(s *workflow.State, intent workflow.HostActionIntent, params workflow.CandidateParameters, mayWrite bool, invoked *bool) (nativeResult, bool, error) {
	if params.Promotion == nil {
		return nativeResult{}, false, fmt.Errorf("promotion has no typed parameters")
	}
	p := *params.Promotion
	target, err := f.deliveryWorkspace(s)
	if err != nil {
		return nativeResult{}, false, err
	}
	plan := promotionPlan(s, p, target)
	observed, found, err := target.ObservedCommit(p.TargetStart.Head, p.Message)
	if err != nil {
		return nativeResult{}, false, err
	}
	if found {
		digest, err := target.TreeDigest(observed)
		if err != nil {
			return nativeResult{}, false, err
		}
		if digest != p.SourceDigest {
			return nativeResult{}, false, fmt.Errorf("observed native promotion values differ from candidate")
		}
		native := f.vcs
		synchronized, err := native.WorkspaceSynchronized(observed)
		if err != nil {
			return nativeResult{}, false, err
		}
		if synchronized {
			message, err := native.Message(observed)
			if err != nil {
				return nativeResult{}, false, err
			}
			facts := func(tree, message string, synchronized bool) workflow.Facts {
				key := native.Name() + ":" + native.Root() + ":" + observed
				return workflow.Facts{Facts: []workflow.Fact{
					{Source: workflow.SourceVCS, Key: key + ":tree", Value: tree},
					{Source: workflow.SourceVCS, Key: key + ":message", Value: message},
					{Source: workflow.SourceVCS, Key: key + ":synchronized", Value: fmt.Sprint(synchronized)},
				}}
			}
			observation := runstate.Observation{Facts: facts(digest, message, synchronized), Read: func() (workflow.Facts, error) {
				tree, err := native.TreeDigest(observed)
				if err != nil {
					return workflow.Facts{}, err
				}
				message, err := native.Message(observed)
				if err != nil {
					return workflow.Facts{}, err
				}
				synchronized, err := native.WorkspaceSynchronized(observed)
				return facts(tree, message, synchronized), err
			}}
			return f.completedPromotion(intent, params, workflow.PromotionObservation{Head: observed, Tree: digest}, observation)
		}
	}
	if found {
		if !mayWrite {
			return nativeResult{committed: true}, false, nil
		}
		pending, err := target.Pending(p.TargetStart.Head, p.Source)
		if err != nil {
			return nativeResult{}, false, err
		}
		if !pending.Clean {
			return nativeResult{}, false, target.VerifyReady()
		}
		if _, err := target.PromotionPrefix(plan); err != nil {
			return nativeResult{}, false, err
		}
		if err = f.admission.write(func() error { *invoked = true; return target.Synchronize(observed) }); err != nil {
			return nativeResult{}, false, err
		}
	}
	if mayWrite {
		if err := f.admission.write(func() error { return target.PrepareSnapshot(p.Source) }); err != nil {
			return nativeResult{}, false, err
		}
	}
	o, err := target.PromotionPrefix(plan)
	if err != nil {
		if latest, exists := s.PromotionIntent(); exists && latest.ActionID != intent.ActionID {
			chain, chainErr := s.PromotionChain(latest)
			if chainErr == nil && slices.ContainsFunc(chain, func(original workflow.HostActionIntent) bool { return original.ActionID == intent.ActionID }) {
				var current workflow.CandidateParameters
				if decodeErr := decodeNativeParams(latest, &current); decodeErr != nil {
					return nativeResult{}, false, decodeErr
				}
				if _, prefixErr := target.PromotionPrefix(promotionPlan(s, *current.Promotion, target)); prefixErr == nil {
					return nativeResult{}, false, nil
				}
			}
		}
		return nativeResult{}, false, err
	}
	complete, err := target.PromotionComplete(plan, o)
	if err != nil {
		return nativeResult{}, false, err
	}
	if !complete {
		if !mayWrite {
			return nativeResult{}, false, nil
		}

		current, err := target.AdvancePromotion(plan, o, func() error {
			if p.SourceWorkspace != "" {
				r, ok := s.NativeResources[p.SourceWorkspace]
				if !ok || r.Identity != p.Source || r.Status != "READY" || s.ResourceCleanupPending(r.ID) {
					return fmt.Errorf("promotion source workspace is not available")
				}
				native := f.resourceWorkspace(s, r)
				if err := native.VerifyReady(); err != nil {
					return err
				}
				head, err := native.Resolve()
				if err != nil {
					return err
				}
				if head != p.Source {
					return fmt.Errorf("promotion source identity drifted")
				}
			}
			return nil
		}, func(effect func() error) error {
			return f.admission.write(func() error { *invoked = true; return effect() })
		})
		if err != nil {
			return nativeResult{}, false, err
		}
		o = current
	}
	projection := workflow.PromotionObservation(o)
	return f.completedPromotion(intent, params, projection, f.promotionObservation(projection, f.observePromotion))
}

func (f *Application) completedPromotion(intent workflow.HostActionIntent, params workflow.CandidateParameters, o workflow.PromotionObservation, observation runstate.Observation) (nativeResult, bool, error) {
	proof := f.promotionReceipt(intent.ActionID, *params.Promotion, o)
	return nativeResult{observation: observation, Candidate: &workflow.CandidateEvidence{ParametersDigest: intent.PayloadDigest, WorkspaceID: params.WorkspaceID, Identity: o.Head, Digest: o.Tree, Promotion: proof}}, true, nil
}

// confirmedRequirementTarget admits only the user's exact pending document
// for the current qualified candidate.
func confirmedRequirementTarget(s *workflow.State, source string, native *vcs.Provider) (bool, error) {
	current := s.Validation
	if current == nil || current.Candidate == nil || current.Candidate.Identity != source || len(current.Waves) == 0 {
		return false, nil
	}
	path := s.RequirementArtifactPath()
	changes, err := native.ChangedPaths()
	if err != nil {
		return false, err
	}
	if len(changes) != 1 || changes[0] != path {
		return false, nil
	}
	head, err := native.Resolve()
	if err != nil {
		return false, err
	}
	entry, err := native.Entry(head, path)
	if err != nil {
		return false, err
	}
	if entry == "" {
		return false, nil
	}
	body, err := os.ReadFile(filepath.Join(native.Root(), filepath.FromSlash(path)))
	if err != nil {
		return false, err
	}
	return RequirementContentRevision(body) == strings.TrimPrefix(current.RequirementRevision, "sha256:"), nil
}

// promotionObservation binds the target prefix consumed by this intent or receipt.
func (f *Application) promotionObservation(value workflow.PromotionObservation, read func() (workflow.PromotionObservation, error)) runstate.Observation {
	native := f.vcs
	facts := func(value workflow.PromotionObservation) workflow.Facts {
		return workflow.Facts{Facts: []workflow.Fact{{Source: workflow.SourceVCS, Key: native.Name() + ":" + native.Root(), Value: value.Digest()}}}
	}
	return runstate.Observation{Facts: facts(value), Read: func() (workflow.Facts, error) {
		current, err := read()
		return facts(current), err
	}}
}

// materialObservation watches the live files behind the materials until the
// event commits. Development keeps writing its outputs meanwhile, and their
// materials hold the confirmed version.
func (f *Application) materialObservation(state *workflow.State, intake IntakePreview) runstate.Observation {
	development := state.DevelopmentMaterialPaths(&intake.IntakeCandidate)
	return intakeObservation(f.root, slices.DeleteFunc(slices.Clone(intake.Materials), func(material IntakeMaterial) bool {
		return development[material.Path]
	}))
}

// intakeObservation binds the complete material sample to its exact file readers.
func intakeObservation(root string, materials []IntakeMaterial) runstate.Observation {
	facts := workflow.Facts{}
	for _, material := range materials {
		path := filepath.Join(root, filepath.FromSlash(material.Path))
		facts.Facts = append(facts.Facts, workflow.Fact{Source: workflow.SourceFile, Key: path, Value: material.Revision})
	}
	return runstate.Observation{Facts: facts, Read: func() (workflow.Facts, error) {
		current := workflow.Facts{}
		for _, fact := range facts.Facts {
			data, err := os.ReadFile(fact.Key)
			if err != nil {
				return workflow.Facts{}, err
			}
			fact.Value = RequirementContentRevision(data)
			current.Facts = append(current.Facts, fact)
		}
		return current, nil
	}}
}

func (f *Application) promotionReceipt(actionID string, p workflow.PromotionParameters, o workflow.PromotionObservation) *workflow.CandidatePromotionReceipt {
	return &workflow.CandidatePromotionReceipt{OperationID: actionID, Provider: f.vcs.Name(), SourceWorkspace: p.SourceWorkspace, Source: p.Source, SourceDigest: p.SourceDigest, TargetRoot: p.TargetRoot, TargetBase: p.TargetBase, TargetStart: p.TargetStart, SupersedesActionID: p.SupersedesActionID, Final: o.Head, FinalDigest: o.Tree}
}
