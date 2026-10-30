package facade

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/requirement"
)

const InvalidIntakeClarification = "INVALID_INTAKE_CLARIFICATION"

// CompleteIntakeClarification records the caller's explicit completion of
// requirement clarification for these materials; it does not confirm startup.
func CompleteIntakeClarification(receipt *IntakeConfirmationReceipt) error {
	digest, err := IntakeDigest(*receipt)
	if err == nil {
		receipt.ClarificationDigest = digest
	}
	return err
}

func validateIntakeClarification(receipt IntakeConfirmationReceipt) error {
	if receipt.ClarificationDigest == "" {
		return fmt.Errorf("%s: requirement clarification completion is missing; complete clarification and precheck with --clarification-complete", InvalidIntakeClarification)
	}
	value, ok := strings.CutPrefix(receipt.ClarificationDigest, "sha256:")
	decoded, err := hex.DecodeString(value)
	if !ok || err != nil || len(decoded) != 32 || strings.ToLower(value) != value {
		return fmt.Errorf("%s: clarificationDigest must be a lowercase sha256 digest", InvalidIntakeClarification)
	}
	digest, err := IntakeDigest(receipt)
	if err != nil {
		return err
	}
	if receipt.ClarificationDigest != digest {
		return fmt.Errorf("%s: requirement clarification completion is outdated for the current materials; clarify the changed requirements and precheck with --clarification-complete", InvalidIntakeClarification)
	}
	return nil
}

// IntakeMaterial is the complete normalized content shown for confirmation.
type IntakeMaterial = protocol.IntakeMaterial

// IntakePreview prepares bindings without confirming them or creating a run.
type IntakePreview struct {
	Content             string                                   `json:"content"`
	Revision            string                                   `json:"revision"`
	RequirementDocument *requirement.FrozenRequirementProjection `json:"requirementDocument,omitempty"`
	Materials           []IntakeMaterial                         `json:"materials"`
	Flow                protocol.FlowProgress                    `json:"flow"`
	IntakeCandidate     IntakeConfirmationReceipt                `json:"intakeCandidate"`
}

// PrepareIntake uses selected files and the existing receipt contract. A
// candidate becomes confirmation evidence only after the user confirms the
// displayed complete material and revisions; Start still rechecks every file.
func PrepareIntake(root, requirementPath, solutionPath string, artifacts []string, structured bool) (IntakePreview, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return IntakePreview{}, err
	}
	relative := func(path string) (string, error) {
		if strings.TrimSpace(path) == "" {
			return "", fmt.Errorf("intake material path is required")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		path, err := filepath.Rel(root, filepath.Clean(path))
		if err != nil || path == "." || !filepath.IsLocal(path) {
			return "", fmt.Errorf("intake material must be a file within the project: %s", path)
		}
		return filepath.ToSlash(path), nil
	}
	requirementPath, err = relative(requirementPath)
	if err != nil {
		return IntakePreview{}, err
	}
	if solutionPath == "" {
		solutionPath = requirementPath
	}
	solutionPath, err = relative(solutionPath)
	if err != nil {
		return IntakePreview{}, err
	}
	paths := []string{requirementPath, solutionPath}
	for _, artifact := range artifacts {
		path, err := relative(artifact)
		if err != nil {
			return IntakePreview{}, err
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	preview := IntakePreview{IntakeCandidate: IntakeConfirmationReceipt{Source: DefaultIntakeSource, Authority: DefaultIntakeAuthority, Transport: DefaultIntakeTransport, RequirementSource: requirementPath}}
	if solutionPath != requirementPath {
		preview.IntakeCandidate.SolutionSource = solutionPath
	}
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			return IntakePreview{}, err
		}
		content := strings.ReplaceAll(string(data), "\r\n", "\n")
		revision := RequirementContentRevision(data)
		preview.Materials = append(preview.Materials, IntakeMaterial{Path: path, Content: content, Revision: revision})
		preview.IntakeCandidate.Artifacts = append(preview.IntakeCandidate.Artifacts, IntakeArtifact{Path: path, Revision: revision})
		if path == requirementPath {
			preview.Content, preview.Revision = content, revision
			preview.IntakeCandidate.RequirementRevision = revision
			document, err := requirement.ParseRequirementProjection(path, data)
			if err == nil {
				preview.RequirementDocument = &document
			} else if structured {
				return IntakePreview{}, err
			}
			plan, err := protocol.ParseDevelopmentPlan(content)
			if err != nil {
				return IntakePreview{}, err
			}
			preview.Flow = protocol.DevelopmentPlanFlow(plan, "draft")
		}
		if path == solutionPath {
			if path != requirementPath {
				plan, err := protocol.ParseDevelopmentPlan(content)
				if err != nil {
					return IntakePreview{}, err
				}
				if plan != nil {
					return IntakePreview{}, fmt.Errorf("formal-gates-plan belongs in the requirement document %s", requirementPath)
				}
			}
			preview.IntakeCandidate.SolutionRevision, preview.IntakeCandidate.SolutionDigest = revision, "sha256:"+revision
		}
	}
	preview.IntakeCandidate.Digest, err = IntakeDigest(preview.IntakeCandidate)
	return preview, err
}

// CheckIntakeCandidate revalidates a saved confirmation candidate's pinned
// artifact bindings and reloads its materials for preview. It records no
// binding, intake, or run.
func CheckIntakeCandidate(root string, receipt IntakeConfirmationReceipt, structured bool) (IntakePreview, error) {
	if err := validateArtifactBindings(root, receipt); err != nil {
		return IntakePreview{}, err
	}
	return prepareConfirmedIntake(root, &receipt, structured)
}

// prepareConfirmedIntake reuses the selected paths of the current confirmation.
func prepareConfirmedIntake(root string, receipt *IntakeConfirmationReceipt, structured bool) (IntakePreview, error) {
	paths := make([]string, len(receipt.Artifacts))
	for i, artifact := range receipt.Artifacts {
		paths[i] = artifact.Path
	}
	preview, err := PrepareIntake(root, receipt.RequirementSource, receipt.SolutionSource, paths, structured)
	preview.IntakeCandidate.IntakeID = receipt.IntakeID
	preview.IntakeCandidate.ClarificationDigest = receipt.ClarificationDigest
	return preview, err
}

// MaterialDelta is the complete ordered difference for one confirmed material.
type MaterialDelta struct {
	Path              string                 `json:"path"`
	BaseRevision      string                 `json:"baseRevision"`
	CandidateRevision string                 `json:"candidateRevision"`
	Hunks             []requirement.TextHunk `json:"hunks"`
}

// captureIntake retains full original materials under their existing receipt.
func captureIntake(root string, receipt *IntakeConfirmationReceipt) (IntakePreview, error) {
	preview, err := prepareConfirmedIntake(root, receipt, false)
	if err != nil {
		return preview, err
	}
	if !slices.Equal(preview.IntakeCandidate.Artifacts, receipt.Artifacts) {
		return preview, fmt.Errorf("confirmed material bytes differ from their original receipt")
	}
	preview.IntakeCandidate = *receipt
	return preview, nil
}

func saveIntake(directory string, preview IntakePreview) error {
	_, err := SaveOriginalCandidate(filepath.Join(directory, "payloads", "intake"), preview)
	return err
}

// confirmedIntake selects evidence using only the current authoritative receipt.
func (f *Facade) confirmedIntake(run Run) (IntakePreview, error) {
	directory := f.stateDir
	if run.MasterRunID != "" {
		directory = filepath.Join(f.root, EngineNamespace, run.MasterRunID)
	}
	paths, err := OriginalPayloadPaths(filepath.Join(directory, "payloads", "intake"))
	if err != nil {
		return IntakePreview{}, err
	}
	digest, err := IntakeDigest(*run.IntakeConfirmationReceipt)
	if err != nil {
		return IntakePreview{}, err
	}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return IntakePreview{}, err
		}
		var preview IntakePreview
		if err := json.Unmarshal(body, &preview); err != nil {
			return IntakePreview{}, err
		}
		original, err := IntakeDigest(preview.IntakeCandidate)
		if err != nil {
			return IntakePreview{}, err
		}
		if original == digest {
			return preview, nil
		}
	}
	return IntakePreview{}, fmt.Errorf("complete confirmed intake materials are unavailable for %s", run.IntakeConfirmationReceipt.RequirementRevision)
}

func materialDelta(base, candidate IntakePreview) ([]MaterialDelta, string) {
	var changes []MaterialDelta
	for i, material := range candidate.Materials {
		original := base.Materials[i]
		hunks := requirement.TextDelta(original.Content, material.Content)
		if len(hunks) != 0 {
			changes = append(changes, MaterialDelta{Path: material.Path, BaseRevision: original.Revision, CandidateRevision: material.Revision, Hunks: hunks})
		}
	}
	digest := controlDigest(struct {
		Base, Candidate IntakeConfirmationReceipt
		Changes         []MaterialDelta
	}{base.IntakeCandidate, candidate.IntakeCandidate, changes})
	return changes, digest
}

func validateIntakeEvidence(preview IntakePreview, receipt IntakeConfirmationReceipt) error {
	expected, err := IntakeDigest(receipt)
	if err != nil {
		return err
	}
	actual, err := IntakeDigest(preview.IntakeCandidate)
	if err != nil {
		return err
	}
	if expected != receipt.Digest || actual != expected || preview.IntakeCandidate.Digest != actual || len(preview.Materials) != len(receipt.Artifacts) {
		return fmt.Errorf("original intake evidence differs from its accepted receipt")
	}
	requirementFound := false
	for i, material := range preview.Materials {
		artifact := receipt.Artifacts[i]
		if material.Path != artifact.Path || material.Revision != artifact.Revision || RequirementContentRevision([]byte(material.Content)) != artifact.Revision {
			return fmt.Errorf("original material content differs from its accepted revision: %s", artifact.Path)
		}
		if material.Path == receipt.RequirementSource {
			requirementFound = true
			if preview.Content != material.Content || preview.Revision != material.Revision || preview.Revision != receipt.RequirementRevision {
				return fmt.Errorf("original requirement evidence differs from its accepted material")
			}
		}
	}
	if !requirementFound {
		return fmt.Errorf("original intake evidence lacks its requirement material")
	}
	if preview.RequirementDocument != nil {
		projection, err := requirement.ParseRequirementProjection(receipt.RequirementSource, []byte(preview.Content))
		if err != nil || controlDigest(projection) != controlDigest(preview.RequirementDocument) {
			return fmt.Errorf("original requirement projection differs from its accepted material")
		}
	}
	return nil
}
