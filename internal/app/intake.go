package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"formal-gates/internal/atomicfile"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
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
type IntakeMaterial = workflow.IntakeMaterial

// IntakePreview prepares bindings without confirming them or creating a run.
type IntakePreview struct {
	Content             string                                   `json:"content"`
	Revision            string                                   `json:"revision"`
	SolutionSource      string                                   `json:"solutionSource"`
	RequirementDocument *requirement.FrozenRequirementProjection `json:"requirementDocument,omitempty"`
	Materials           []IntakeMaterial                         `json:"materials"`
	Flow                workflow.FlowProgress                    `json:"flow"`
	IntakeCandidate     IntakeConfirmationReceipt                `json:"intakeCandidate"`
}

// intakeFiles carries the original bytes and their proofs within one intake check.
// A nil entry is a file development writes, which is no material of the requirement.
type intakeFiles map[string]*intakeFile

type intakeFile struct {
	body           []byte
	revision       string
	projectionPath string
	projection     *requirement.FrozenRequirementProjection
	projectionErr  error
}

func (files intakeFiles) read(path string) (*intakeFile, error) {
	if file := files[path]; file != nil {
		return file, nil
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file := &intakeFile{body: body, revision: RequirementContentRevision(body)}
	if files != nil {
		files[path] = file
	}
	return file, nil
}

func (file *intakeFile) document(path string) (*requirement.FrozenRequirementProjection, error) {
	if file.projectionPath != path {
		projection, err := requirement.ParseRequirementProjection(path, file.body)
		file.projection, file.projectionErr = &projection, err
		file.projectionPath = path
	}
	return file.projection, file.projectionErr
}

// PrepareIntake uses selected files and the existing receipt contract. A
// candidate becomes confirmation evidence only after the user confirms the
// displayed complete material and revisions; Start still rechecks every file.
func PrepareIntake(root, requirementPath, solutionPath string, artifacts []string, structured bool) (IntakePreview, error) {
	preview, err := intakeFiles{}.prepareIntake(root, requirementPath, solutionPath, artifacts, structured)
	if err != nil {
		return preview, err
	}
	if err := preview.validateRouteDraft(); err != nil {
		return IntakePreview{}, err
	}
	return preview, nil
}

// validateRouteDraft checks the document's route draft as the development plan
// it is used for. Once a plan is settled, only a draft rewritten to the user's
// note on that plan is used again.
func (preview IntakePreview) validateRouteDraft() error {
	plan, err := workflow.ParseDevelopmentPlan(preview.Content)
	if err != nil || plan == nil {
		return err
	}
	if _, err := developmentplan.DevelopmentTopology(plan); err != nil {
		return workflow.RejectPlanValidation(err)
	}
	if preview.RequirementDocument != nil {
		points, _ := requirement.ProjectPoints(*preview.RequirementDocument)
		if err := developmentplan.ValidateRequirementCoverage(plan, points, nil); err != nil {
			return workflow.RejectPlanValidation(err)
		}
	}
	return workflow.RejectPlanValidation(developmentplan.ValidateProjectChecks(plan))
}

func (files intakeFiles) prepareIntake(root, requirementPath, solutionPath string, artifacts []string, structured bool) (IntakePreview, error) {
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
		original := path
		path, err := filepath.Rel(root, filepath.Clean(path))
		if err != nil || path == "." || !filepath.IsLocal(path) {
			return "", fmt.Errorf("intake material must be a file within the project: %s", original)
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
	explicit := slices.Clone(paths)
	var references []string
	if !strings.HasPrefix(requirementPath, ".gates/tmp/repair-requirements/") {
		formal, err := files.read(filepath.Join(root, filepath.FromSlash(requirementPath)))
		if err != nil {
			return IntakePreview{}, err
		}
		references, err = referencedIntakePaths(root, requirementPath, string(formal.body))
		if err != nil {
			return IntakePreview{}, err
		}
		references = slices.DeleteFunc(references, func(path string) bool {
			file, known := files[filepath.Join(root, filepath.FromSlash(path))]
			return known && file == nil
		})
	}
	paths = append(paths, references...)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	preview := IntakePreview{SolutionSource: solutionPath, IntakeCandidate: IntakeConfirmationReceipt{Source: DefaultIntakeSource, Authority: DefaultIntakeAuthority, Transport: DefaultIntakeTransport, RequirementSource: requirementPath}}
	if solutionPath != requirementPath {
		preview.IntakeCandidate.SolutionSource = solutionPath
	}
	for _, path := range paths {
		referenced := !slices.Contains(explicit, path)
		if settings.RuntimePath(path) && !(path == requirementPath && strings.HasPrefix(path, ".gates/tmp/repair-requirements/")) {
			if referenced {
				continue
			}
			return IntakePreview{}, fmt.Errorf("intake material is program-owned configuration or runtime content and cannot be selected: %s", path)
		}
		file, err := files.read(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			return IntakePreview{}, err
		}
		data := file.body
		if referenced && (!utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0) {
			continue
		}
		content := strings.ReplaceAll(string(data), "\r\n", "\n")
		revision := file.revision
		preview.Materials = append(preview.Materials, IntakeMaterial{Path: path, Content: content, Revision: revision})
		preview.IntakeCandidate.Artifacts = append(preview.IntakeCandidate.Artifacts, IntakeArtifact{Path: path, Revision: revision, Referenced: referenced})
		if path == requirementPath {
			if strings.HasPrefix(path, ".gates/tmp/repair-requirements/") && strings.TrimSuffix(filepath.Base(path), ".md") != revision {
				return IntakePreview{}, fmt.Errorf("repair archives cannot be edited in place; use workflow repair --previous %s to record a new scope revision", path)
			}
			preview.Content, preview.Revision = content, revision
			preview.IntakeCandidate.RequirementRevision = revision
			document, err := file.document(path)
			if err == nil {
				preview.RequirementDocument = document
			} else if structured {
				return IntakePreview{}, err
			}
			plan, err := workflow.ParseDevelopmentPlan(content)
			if err != nil {
				return IntakePreview{}, err
			}
			preview.Flow = workflow.DevelopmentPlanFlow(plan, "draft")
		}
		if path == solutionPath {
			if path != requirementPath {
				plan, err := workflow.ParseDevelopmentPlan(content)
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
	return intakeFiles{}.checkCandidate(root, receipt, structured)
}

func (files intakeFiles) checkCandidate(root string, receipt IntakeConfirmationReceipt, structured bool) (IntakePreview, error) {
	if err := files.validateBindings(root, receipt); err != nil {
		return IntakePreview{}, err
	}
	return files.prepareConfirmed(root, &receipt, structured)
}

// runIntakeFiles starts an intake check during a run. The files development
// writes are its outputs: a confirmed one keeps its confirmed version, and any
// other stays out of the materials.
func (f *Application) runIntakeFiles(state *workflow.State) (intakeFiles, error) {
	files := intakeFiles{}
	for _, output := range state.DevelopmentOutputs() {
		files[filepath.Join(f.root, filepath.FromSlash(output))] = nil
	}
	receipt := state.CurrentIntakeConfirmation()
	development := state.DevelopmentMaterialPaths(receipt)
	if len(development) == 0 {
		return files, nil
	}
	confirmed, err := f.retainedIntake(state, receipt)
	if err != nil {
		return nil, err
	}
	for _, material := range confirmed.Materials {
		if development[material.Path] {
			files[filepath.Join(f.root, filepath.FromSlash(material.Path))] = &intakeFile{body: []byte(material.Content), revision: material.Revision}
		}
	}
	return files, nil
}

// validateMaterials requires the receipt to hold what the run has now.
func (f *Application) validateMaterials(receipt IntakeConfirmationReceipt) error {
	snapshot, err := f.engine.Load()
	if err != nil {
		return err
	}
	files, err := f.runIntakeFiles(snapshot.State)
	if err != nil {
		return err
	}
	return files.validateBindings(f.root, receipt)
}

// currentIntake prepares the materials of the run's confirmation as they are now.
func (f *Application) currentIntake(state *workflow.State) (IntakePreview, error) {
	files, err := f.runIntakeFiles(state)
	if err != nil {
		return IntakePreview{}, err
	}
	return files.prepareConfirmed(f.root, state.CurrentIntakeConfirmation(), true)
}

// prepareConfirmed reuses the selected paths of the confirmation.
func (files intakeFiles) prepareConfirmed(root string, receipt *IntakeConfirmationReceipt, structured bool) (IntakePreview, error) {
	var paths []string
	for _, artifact := range receipt.Artifacts {
		if !artifact.Referenced {
			paths = append(paths, artifact.Path)
		}
	}
	preview, err := files.prepareIntake(root, receipt.RequirementSource, receipt.SolutionSource, paths, structured)
	if err != nil {
		return preview, err
	}
	preview.IntakeCandidate.IntakeID = receipt.IntakeID
	preview.IntakeCandidate.ClarificationDigest = receipt.ClarificationDigest
	return preview, BindIntakeSource(&preview.IntakeCandidate, receipt.VCS, receipt.BaseSnapshot)
}

// BindIntakeSource records the version control and named baseline an intake's
// run uses. They are part of what the user selects a configuration for.
func BindIntakeSource(receipt *IntakeConfirmationReceipt, vcs, baseSnapshot string) (err error) {
	receipt.VCS, receipt.BaseSnapshot = vcs, baseSnapshot
	receipt.Digest, err = IntakeDigest(*receipt)
	return err
}

// MaterialDelta is the complete ordered difference for one confirmed material.
type MaterialDelta struct {
	Path              string                 `json:"path"`
	BaseRevision      string                 `json:"baseRevision"`
	CandidateRevision string                 `json:"candidateRevision"`
	Hunks             []requirement.TextHunk `json:"hunks"`
}

// capture retains full original materials under their existing receipt.
func (files intakeFiles) capture(root string, receipt *IntakeConfirmationReceipt) (IntakePreview, error) {
	preview, err := files.prepareConfirmed(root, receipt, false)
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
	_, _, err := SaveOriginalCandidate(filepath.Join(directory, "payloads", "intake"), preview)
	return err
}

// retainedIntake reads the complete materials the run confirmed under receipt.
func (f *Application) retainedIntake(state *workflow.State, receipt *IntakeConfirmationReceipt) (IntakePreview, error) {
	run := Run{IntakeConfirmationReceipt: receipt}
	if state.SliceChild != nil {
		run.MasterRunID = state.SliceChild.MasterRunID
	}
	return f.confirmedIntake(run)
}

// confirmedIntake selects evidence using only the current authoritative receipt.
func (f *Application) confirmedIntake(run Run) (IntakePreview, error) {
	directory := f.stateDir
	if run.MasterRunID != "" {
		directory = filepath.Join(f.root, EngineNamespace, run.MasterRunID)
	}
	paths, err := OriginalPayloadPaths(filepath.Join(directory, "payloads", "intake"))
	if err != nil {
		return IntakePreview{}, err
	}
	for _, path := range paths {
		body, err := atomicfile.ReadFile(path)
		if err != nil {
			return IntakePreview{}, err
		}
		var preview IntakePreview
		if err := json.Unmarshal(body, &preview); err != nil {
			return IntakePreview{}, err
		}
		if preview.IntakeCandidate.Digest == run.IntakeConfirmationReceipt.Digest {
			if err := validateIntakeEvidence(preview, *run.IntakeConfirmationReceipt); err != nil {
				return IntakePreview{}, err
			}
			return preview, nil
		}
	}
	return IntakePreview{}, fmt.Errorf("complete confirmed intake materials are unavailable for %s", run.IntakeConfirmationReceipt.RequirementRevision)
}

func materialDelta(base, candidate IntakePreview) ([]MaterialDelta, string) {
	originals, current := map[string]IntakeMaterial{}, map[string]IntakeMaterial{}
	var paths []string
	for _, material := range base.Materials {
		originals[material.Path] = material
		paths = append(paths, material.Path)
	}
	for _, material := range candidate.Materials {
		current[material.Path] = material
		paths = append(paths, material.Path)
	}
	slices.Sort(paths)
	var changes []MaterialDelta
	for _, path := range slices.Compact(paths) {
		original, material := originals[path], current[path]
		hunks := requirement.TextDelta(original.Content, material.Content)
		if len(hunks) != 0 || original.Revision != material.Revision {
			changes = append(changes, MaterialDelta{Path: path, BaseRevision: original.Revision, CandidateRevision: material.Revision, Hunks: hunks})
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

var intakeReference = regexp.MustCompile("\\]\\(<([^>\\r\\n]+)>\\)|\\]\\(([^)\\s]+)\\)|\\x60([^\\x60\\r\\n]+)\\x60")

// referencedIntakePaths collects existing local files named by the requirement.
// Relative references resolve beside the requirement, then from the project root.
func referencedIntakePaths(root, source, content string) ([]string, error) {
	text, err := workflow.RequirementBusinessContent(content)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, match := range intakeReference.FindAllStringSubmatch(text, -1) {
		for _, path := range match[1:] {
			if path != "" {
				candidates = append(candidates, path)
			}
		}
	}
	candidates = append(candidates, strings.FieldsFunc(intakeReference.ReplaceAllString(text, ""), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("`\"'[]()<>，。；;、（）【】：", r)
	})...)
	slices.Sort(candidates)
	var paths []string
	for _, candidate := range slices.Compact(candidates) {
		candidate = strings.ReplaceAll(strings.TrimRight(candidate, ".,"), "\\", "/")
		path := candidate
		if reference, err := url.Parse(candidate); err == nil {
			if reference.Scheme != "" || reference.Host != "" {
				continue
			}
			path = reference.Path
		}
		if filepath.Ext(path) == "" && !strings.Contains(path, "/") || strings.ContainsAny(path, "\x00<>:\"|?*\x60") || filepath.IsAbs(filepath.FromSlash(path)) {
			continue
		}
		for _, directory := range []string{filepath.Dir(filepath.FromSlash(source)), "."} {
			relative := filepath.Clean(filepath.Join(directory, filepath.FromSlash(path)))
			if !filepath.IsLocal(relative) {
				continue
			}
			info, err := os.Stat(filepath.Join(root, relative))
			if err != nil {
				continue
			}
			if info.Mode().IsRegular() {
				paths = append(paths, filepath.ToSlash(relative))
				break
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// RequirementContentRevision identifies requirement text independent of line endings.
func RequirementContentRevision(data []byte) string {
	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func (f *Application) submitRequirementObservation(eventID workflow.EventID, revision, source string) error {
	data, err := os.ReadFile(filepath.Join(f.root, source))
	if err != nil {
		return err
	}
	event := workflow.Event{ID: eventID, Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: revision, Validation: &workflow.ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: revision, Document: string(data)}}}
	_, err = f.engine.Submit(event, intakeObservation(f.root, []IntakeMaterial{{Path: source, Revision: RequirementContentRevision(data)}}))
	return err
}
