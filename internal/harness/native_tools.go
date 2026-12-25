package harness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

const nativeWorkspaceTool = "workspace"
const nativeSemanticTool = "submit_semantics"
const nativeCommandTool = "run_command"
const nativeToolContextFile = "native-tool-context.json"
const nativeControlMethod = "formal-gates/nativeControl"
const relatedRequestKey = "formal-gates/related-request-id"

var nativeToolRecords = []string{worker.ToolCallsFile, nativeToolContextFile}

var errNativeControlUnavailable = errors.New("HOST_PERMISSION_UNAVAILABLE: this host connection has not advertised native control execution; the original Ask remains pending")
var errNativeControlRequestUnavailable = errors.New("HOST_PERMISSION_UNAVAILABLE: no original live host permission call is available; the original Ask remains pending")

// signedGrant decodes the runner request's signed execution grant
// (binding.execution_grant); its Method is empty when none was signed. A
// field of the wrong type leaves the others decoded, so the method still
// decides which tools the runner holds.
func signedGrant(request any) host.ExecutionGrant {
	var grant host.ExecutionGrant
	_ = decodeValue(getOf(getOf(request, "binding"), host.ExecutionGrantField), &grant)
	return grant
}

// decodeValue decodes a generic JSON value into its typed wire form.
func decodeValue(value, target any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target)
}

func nativeCommands(request any) bool {
	if signedGrant(request).ControllerCommands() {
		return false
	}
	if getOf(request, "engine") == nil {
		return getOf(request, "read_only") == false
	}
	path := textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "path"))
	body, err := atomicfile.ReadFile(path)
	var material worker.Material
	return err == nil && json.Unmarshal(body, &material) == nil && worker.NativeCommands(material.Input.Handler)
}

func nativeCommandToolEligible(directory, tool string) (bool, error) {
	if tool == "" || strings.HasPrefix(tool, "mcp_") {
		return false, nil
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	return err == nil && nativeCommands(request), err
}

func nativeToolArguments(request any, questionTools ...string) []string {
	if nativeCommands(request) {
		return nil
	}
	return []string{"--tools", strings.Join(append([]string{"AskUserQuestion"}, questionTools...), ",")}
}

// Published listings and reads are tool evidence. Their positions retain the
// original paths and bytes across native process restarts; they are not run state.
type nativeToolFact struct {
	Action        string                  `json:"action"`
	Workspace     string                  `json:"workspace"`
	Job           string                  `json:"job"`
	RequestDigest string                  `json:"requestDigest"`
	Kind          string                  `json:"kind"`
	Paths         []string                `json:"paths,omitempty"`
	Content       []byte                  `json:"content,omitempty"`
	SourceResult  string                  `json:"sourceResult,omitempty"`
	TurnID        string                  `json:"turnId,omitempty"`
	Checks        []plan.DevelopmentCheck `json:"checks,omitempty"`
	FrozenWrite   *workflow.FrozenWrite   `json:"frozenWrite,omitempty"`
	CallID        string                  `json:"callId,omitempty"`
	// Review numbers the fact that holds the case review this submission completes.
	Review int `json:"review,omitempty"`
}

type nativeWorkspaceTools struct {
	runtimeFiles                                          vcs.RuntimeFiles
	directory, workspace, action, requestDigest, evidence string
	provider                                              string
	execution                                             workflow.ExecutionRef
	callID                                                string
	readOnly, hostWorker                                  bool
	controllerCommands                                    bool
	controllerEditChecks                                  bool
	confinement                                           *host.Confinement
	facts                                                 []nativeToolFact
	factOffset                                            int64
	verifiedRequests                                      map[string]string
	factsHash                                             hash.Hash
	pendingEdits                                          []int
	services                                              ExecutionServices
	material                                              *worker.Material
	confirmRead                                           func() error
	access                                                worker.WorkspaceAccess
}

type nativeToolContext struct {
	Action        string `json:"action"`
	Workspace     string `json:"workspace"`
	RequestDigest string `json:"requestDigest"`
	FactCount     int    `json:"factCount"`
	FactDigest    string `json:"factDigest"`
}

func (c nativeToolContext) verifyFact(directory string, fact nativeToolFact, verified map[string]string) error {
	if fact.Action != c.Action || fact.Workspace != c.Workspace {
		return fmt.Errorf("published native tool facts belong to another action/workspace")
	}
	if digest, ok := verified[fact.Job]; ok {
		if digest != fact.RequestDigest {
			return fmt.Errorf("published native tool facts differ from their original request")
		}
		return nil
	}
	owner, originalOwner := directory, fact.Job
	if c.Action != "" {
		owner, originalOwner = filepath.Dir(directory), filepath.Dir(fact.Job)
	}
	if resolveNativePath(owner) != resolveNativePath(originalOwner) {
		return fmt.Errorf("published native tool facts belong to another job owner")
	}
	request, digest, err := readNativeRequest(fact.Job)
	if digest == "" || digest != fact.RequestDigest {
		return fmt.Errorf("published native tool facts differ from their original request")
	}
	if err != nil {
		return err
	}
	if resolveNativePath(textOf(getOf(request, "workspace"))) != c.Workspace {
		return fmt.Errorf("published tool target differs from original workspace")
	}
	if c.Action != "" && textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "actionId")) != c.Action {
		return fmt.Errorf("published native tool fact has no original issued action")
	}
	verified[fact.Job] = digest
	return nil
}

func newNativeWorkspaceTools(directory string, services ExecutionServices) (*nativeWorkspaceTools, error) {
	t, _, err := loadNativeWorkspaceTools(directory, services, false)
	return t, err
}

func loadNativeWorkspaceTools(directory string, services ExecutionServices, declaration bool) (*nativeWorkspaceTools, *workflow.WorkerInput, error) {
	t, request, err := openNativeWorkspaceTools(directory, services)
	if err != nil {
		return nil, nil, err
	}
	input, err := t.loadIssuedMaterial(request, declaration)
	return t, input, err
}

func (t *nativeWorkspaceTools) loadIssuedMaterial(request any, declaration bool) (*workflow.WorkerInput, error) {
	if getOf(request, "engine") == nil {
		if declaration {
			return nil, nil
		}
		return nil, t.refreshFacts()
	}
	var material worker.Material
	var input *workflow.WorkerInput
	if t.services.EvidenceWindow != nil {
		access, err := t.services.EvidenceWindow(t.directory, t.requestDigest, declaration)
		if err != nil {
			return nil, err
		}
		defer access.Release()
		material, input, err = access.Context()
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		material, err = issuedMaterialFile(request)
		if err != nil {
			return nil, err
		}
	}
	if err := t.setIssuedMaterial(material); err != nil {
		return nil, err
	}
	if declaration {
		return input, nil
	}
	return nil, t.refreshFacts()
}

func issuedMaterialFile(request any) (material worker.Material, err error) {
	body, err := atomicfile.ReadFile(textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "path")))
	if err == nil {
		err = json.Unmarshal(body, &material)
	}
	return material, err
}

// runnerToolDeclaration reads the tools a runner offers from its original
// request and issued material file, outside any engine evidence window.
func runnerToolDeclaration(directory string) (*nativeWorkspaceTools, error) {
	request, digest, err := readNativeRequest(directory)
	if err != nil {
		return nil, err
	}
	t, err := nativeWorkspaceToolsFor(directory, request, digest)
	if err != nil || getOf(request, "engine") == nil {
		return t, err
	}
	material, err := issuedMaterialFile(request)
	if err != nil {
		return nil, err
	}
	return t, t.setIssuedMaterial(material)
}

func openNativeWorkspaceTools(directory string, services ExecutionServices) (*nativeWorkspaceTools, any, error) {
	request, digest, err := services.nativeRequest(directory)
	if err != nil {
		return nil, nil, err
	}
	t, err := nativeWorkspaceToolsFor(directory, request, digest)
	if err != nil {
		return nil, nil, err
	}
	t.hostWorker = isHostExecution(directory, services)
	t.services = services
	return t, request, nil
}

func nativeWorkspaceToolsFor(directory string, request any, digest string) (*nativeWorkspaceTools, error) {
	workspace := textOf(getOf(request, "workspace"))
	readOnly, ok := getOf(request, "read_only").(bool)
	if !ok || !filepath.IsAbs(workspace) {
		return nil, fmt.Errorf("native tools require the original workspace and read-only policy")
	}
	t := &nativeWorkspaceTools{provider: textOf(getOf(request, "provider")), directory: directory, workspace: resolveNativePath(workspace), readOnly: readOnly, requestDigest: digest, evidence: filepath.Join(directory, "tool-facts.jsonl")}
	grant := signedGrant(request)
	t.controllerCommands = grant.ControllerCommands()
	t.controllerEditChecks = grant.Handoff != nil && grant.Handoff.EditChecks
	t.confinement = grant.Confinement
	t.runtimeFiles = lifecycle.VCSRuntimeFiles(vcs.RuntimeFiles{})
	if getOf(request, "engine") != nil {
		execution, err := json.Marshal(getOf(getOf(request, "engine"), "execution"))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(execution, &t.execution); err != nil {
			return nil, err
		}
		t.action = textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "actionId"))
		// Physical executions of the same action share its material and tool facts.
		if t.action != "" {
			t.evidence = filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")
		}
	}
	return t, nil
}

func (t *nativeWorkspaceTools) setIssuedMaterial(material worker.Material) error {
	if material.Input.Pending.ActionID != t.action || material.Input.Validation != nil && material.Input.Validation.Workspace != nil && resolveNativePath(material.Input.Validation.Workspace.Path) != t.workspace {
		return fmt.Errorf("native tools action or workspace differs from issued material")
	}
	t.material = &material
	return nil
}

func (t *nativeWorkspaceTools) allowsNativeCommands() bool {
	if t.material != nil {
		return worker.NativeCommands(t.material.Input.Handler)
	}
	return !t.readOnly
}

func (t *nativeWorkspaceTools) offersControllerCommand() bool {
	return t.controllerCommands && t.allowsNativeCommands()
}

// handsOffCommands reports that run_command and relayed edit checks run in the
// controller's own session and so carry its original call binding.
func (t *nativeWorkspaceTools) handsOffCommands() bool {
	return t.controllerCommands && t.confinement == nil
}

func (t *nativeWorkspaceTools) refreshFacts() error {
	if t.factsHash == nil {
		t.factsHash = sha256.New()
		t.verifiedRequests = map[string]string{t.directory: t.requestDigest}
	}
	file, err := os.Open(t.evidence)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(t.factOffset, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReader(file)
	owner := nativeToolContext{Action: t.action, Workspace: t.workspace}
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		var fact nativeToolFact
		if err := json.Unmarshal(line, &fact); err != nil {
			return err
		}
		if err := owner.verifyFact(t.directory, fact, t.verifiedRequests); err != nil {
			return err
		}
		t.factsHash.Write(line)
		t.facts = append(t.facts, fact)
		if fact.Kind == "edit" {
			t.pendingEdits = append(t.pendingEdits, len(t.facts))
		}
		t.factOffset += int64(len(line))
	}
}

func (t *nativeWorkspaceTools) recordCall(request json.RawMessage, result any) (err error) {
	defer func() {
		t.leaveExecutionWindow()
		confirmRead := t.confirmRead
		t.confirmRead = nil
		if err == nil && confirmRead != nil {
			err = confirmRead()
		}
		if err == nil && t.material != nil && t.services.Observed != nil {
			err = t.observeSubmission(request, result)
		}
	}()
	if t.action != "" && t.access.Release == nil && t.services.EvidenceWindow != nil {
		access, err := t.services.EvidenceWindow(t.directory, t.requestDigest, false)
		if err != nil {
			return err
		}
		defer access.Release()
	}
	if err := t.refreshFacts(); err != nil {
		return err
	}
	context := nativeToolContext{Action: t.action, Workspace: t.workspace, RequestDigest: t.requestDigest, FactCount: len(t.facts), FactDigest: hex.EncodeToString(t.factsHash.Sum(nil))}
	if err := writeAtomicJSON(filepath.Join(t.directory, nativeToolContextFile), context); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"request": request, "result": result})
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(t.directory, worker.ToolCallsFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(body, '\n'))
	if err == nil {
		err = atomicfile.Sync(file)
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func nativeToolEvidenceFiles(directory string, facts []nativeToolFact) ([]string, error) {
	if facts == nil {
		return nil, nil
	}
	files := nativeToolRecords
	for index, fact := range facts {
		if fact.Kind != "edit" {
			continue
		}
		for check := range fact.Checks {
			relative, err := filepath.Rel(directory, editCheckDirectory(fact, index+1, check))
			if err != nil {
				return nil, err
			}
			for _, name := range []string{"request.json", "exit.json", "stdout.log", "stderr.log"} {
				files = append(files, filepath.Join(relative, name))
			}
		}
	}
	return files, nil
}

// sourceFactKinds keep their number when the same content is read again, so
// every page of it carries the same one.
var sourceFactKinds = []string{"read", "listing", "requirement", "material", "stdin", "message"}

func (t *nativeWorkspaceTools) publish(f nativeToolFact) (int, error) {
	f.Action, f.Workspace, f.RequestDigest = t.action, t.workspace, t.requestDigest
	f.Job = t.directory
	// Fact paths are repository-relative; store them with canonical slash
	// separators so assembled references validate on any host filesystem.
	for i, p := range f.Paths {
		f.Paths[i] = filepath.ToSlash(p)
	}
	if slices.Contains(sourceFactKinds, f.Kind) {
		for i, fact := range t.facts {
			if fact.Kind == f.Kind && slices.Equal(fact.Paths, f.Paths) && bytes.Equal(fact.Content, f.Content) {
				return i + 1, nil
			}
		}
	}
	body, err := json.Marshal(f)
	if err != nil {
		return 0, err
	}
	file, err := os.OpenFile(t.evidence, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	_, err = file.Write(append(body, '\n'))
	if err == nil {
		err = atomicfile.Sync(file)
	}
	closeErr := file.Close()
	if err != nil {
		return 0, err
	}
	if closeErr != nil {
		return 0, closeErr
	}
	t.factsHash.Write(append(body, '\n'))
	t.factOffset += int64(len(body) + 1)
	t.facts = append(t.facts, f)
	return len(t.facts), nil
}

func (t *nativeWorkspaceTools) publishRead(relative string, body []byte) (int, error) {
	return t.publish(nativeToolFact{Kind: "read", Paths: []string{relative}, Content: body})
}

func (t *nativeWorkspaceTools) fact(number int, kind string) (nativeToolFact, error) {
	if number < 1 || number > len(t.facts) || t.facts[number-1].Kind != kind {
		return nativeToolFact{}, fmt.Errorf("select an original published %s fact", kind)
	}
	return t.facts[number-1], nil
}

func (t *nativeWorkspaceTools) testOwned(relative string) bool {
	if t.material == nil || t.material.Input.Handler != definition.HandlerGate || t.material.Input.Validation == nil || t.material.Input.Validation.Gate == nil {
		return false
	}
	return testOwnedPath(relative, t.material.Input.Validation.Gate.TestOwnedPaths)
}

func testOwnedPath(relative string, paths []string) bool {
	for _, owned := range paths {
		if filepath.Clean(relative) == filepath.Clean(filepath.FromSlash(owned)) {
			return true
		}
	}
	return false
}

// Runtime content stays outside every workspace duty.
func (t *nativeWorkspaceTools) visible(relative, resolved string) bool {
	resolvedRelative, err := filepath.Rel(t.workspace, resolved)
	if err != nil || resolvedRelative == ".." || strings.HasPrefix(resolvedRelative, ".."+string(filepath.Separator)) {
		return false
	}
	if t.runtimeFiles.ContainsFile(resolved) {
		return false
	}
	evidenceRelative, err := filepath.Rel(resolveNativePath(filepath.Dir(t.evidence)), resolved)
	if err != nil || evidenceRelative != ".." && !strings.HasPrefix(evidenceRelative, ".."+string(filepath.Separator)) {
		return false
	}
	return !settings.RuntimePath(relative) && !settings.RuntimePath(resolvedRelative)
}

type workspacePathHidden string

func (err workspacePathHidden) Error() string { return string(err) }

func (t *nativeWorkspaceTools) path(relative string, followLeaf bool) (string, error) {
	if filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(filepath.Clean(relative), ".."+string(filepath.Separator)) {
		return "", workspacePathHidden("target must belong to the issued workspace")
	}
	path := filepath.Join(t.workspace, relative)
	var resolved string
	var err error
	if followLeaf {
		resolved, err = filepath.EvalSymlinks(path)
	} else {
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
		resolved, err = filepath.Join(parent, filepath.Base(path)), parentErr
	}
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(t.workspace, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", workspacePathHidden("target resolves outside the issued workspace")
	}
	if t.testOwned(relative) || t.testOwned(rel) {
		return "", workspacePathHidden("test-owned content is outside the issued gate duty")
	}
	checked := resolved
	if !followLeaf {
		checked = resolveNativePath(path)
	}
	if !t.visible(relative, checked) {
		return "", workspacePathHidden("runtime content is outside the issued workspace duty")
	}
	return resolved, nil
}

type nativeWorkspaceArguments struct {
	Material      int    `json:"material,omitempty"`
	Section       string `json:"section,omitempty"`
	Action        string `json:"action"`
	Query         string `json:"query,omitempty"`
	Listing       int    `json:"listing,omitempty"`
	Entry         int    `json:"entry,omitempty"`
	Record        int    `json:"record,omitempty"`
	Read          int    `json:"read,omitempty"`
	SourceRead    int    `json:"sourceRead,omitempty"`
	SourceFrom    int    `json:"sourceFrom,omitempty"`
	SourceTo      int    `json:"sourceTo,omitempty"`
	From          int    `json:"from,omitempty"`
	To            int    `json:"to,omitempty"`
	Name          string `json:"name,omitempty"`
	Content       string `json:"content,omitempty"`
	Executable    *bool  `json:"executable,omitempty"`
	TargetListing int    `json:"targetListing,omitempty"`
	TargetEntry   int    `json:"targetEntry,omitempty"`

	Trials []worker.TrialRequest `json:"trials,omitempty"`
}

// Execution admission covers qualification and local mutation. Owned commands
// and their observation run after releasing the original write window.
func (t *nativeWorkspaceTools) enterExecutionWindow() error {
	if t.access.Release != nil {
		return nil
	}
	request, err := readJSONFile(filepath.Join(t.directory, "native-request.json"))
	if err != nil {
		return err
	}
	access, err := admitWorkspace(t.directory, objectOrEmpty(request), t.services)
	if err != nil {
		return err
	}
	t.access = access
	if getOf(request, "engine") != nil {
		t.runtimeFiles = lifecycle.VCSRuntimeFiles(access.Files)
	}
	if access.Context != nil {
		issued, input, err := access.Context()
		if err == nil {
			err = t.setIssuedMaterial(issued)
		}
		if err == nil && input != nil {
			err = t.applyBusinessContext(*input)
		}
		if err != nil {
			t.leaveExecutionWindow()
			return err
		}
	}
	if t.action != "" && t.material == nil {
		t.leaveExecutionWindow()
		return fmt.Errorf("workspace admission did not provide its original worker material")
	}
	return nil
}

func (t *nativeWorkspaceTools) leaveExecutionWindow() {
	if t.access.Release != nil {
		t.access.Release()
	}
	t.access = worker.WorkspaceAccess{}
}

// invokeCall leaves the current window to recordCall. Adapter failures before
// recording still release it when the exchange ends.
func (t *nativeWorkspaceTools) invokeCall(ctx context.Context, name string, raw json.RawMessage, nativeTurn ...string) (any, error) {
	if err := t.enterExecutionWindow(); err != nil {
		return nil, err
	}
	if err := t.refreshFacts(); err != nil {
		return nil, err
	}
	for len(t.pendingEdits) > 0 {
		number := t.pendingEdits[0]
		fact := t.facts[number-1]
		checks, _, err := editFactChecks(fact)
		if err != nil {
			return nil, err
		}
		for index := range checks {
			if _, err := os.Stat(filepath.Join(editCheckDirectory(fact, number, index), "exit.json")); os.IsNotExist(err) || fact.CallID != "" {
				if _, err := t.completeEditChecks(ctx, number, ""); err != nil {
					return nil, err
				}
				break
			} else if err != nil {
				return nil, err
			}
		}
		t.pendingEdits = t.pendingEdits[1:]
	}
	if err := t.enterExecutionWindow(); err != nil {
		return nil, err
	}
	var err error
	var value any
	switch name {
	case nativeWorkspaceTool:
		value, err = t.workspaceOperation(ctx, raw)
	case nativeSemanticTool:
		var turnID string
		if len(nativeTurn) != 0 {
			turnID = nativeTurn[0]
		}
		value, err = t.submitSemantics(raw, turnID)
	default:
		return nil, fmt.Errorf("unknown native tool")
	}
	return value, err
}

func (t *nativeWorkspaceTools) workspaceOperation(ctx context.Context, raw json.RawMessage) (any, error) {
	a, err := t.workspaceArguments(raw)
	if err != nil {
		return nil, err
	}
	relative := "."
	if a.Listing != 0 {
		fact, err := t.fact(a.Listing, "listing")
		if err != nil {
			return nil, err
		}
		if a.Entry < 1 || a.Entry > len(fact.Paths) {
			return nil, fmt.Errorf("select an entry from the original listing")
		}
		relative = fact.Paths[a.Entry-1]
	}
	switch a.Action {
	case "payload":
		return t.readMessagePayload(a)
	case "message":
		return t.readMessage(a)
	case "context":
		return t.readContext(a)
	case "requirement":
		return t.readRequirement(a)
	case "comparison":
		return t.compareWorkspace(a)
	case "trial":
		return t.trials(ctx, a.Trials)
	case "search":
		return t.searchWorkspace(a, relative)
	case "list":
		return t.listWorkspace(a, relative)
	case "read":
		return t.readWorkspaceFile(a, relative)
	case "replace", "copy-range":
		return t.replaceRange(ctx, raw, a)
	case "executable":
		return t.setExecutable(ctx, raw, a, relative)
	case "create", "mkdir":
		return t.createEntry(ctx, raw, a, relative)
	case "copy", "move":
		return t.copyOrMove(ctx, raw, a, relative)
	case "remove":
		return t.removeEntry(ctx, raw, a, relative)
	default:
		return nil, fmt.Errorf("unknown workspace action")
	}
}

// readRequirement reads a confirmed source from the issued material.
func (t *nativeWorkspaceTools) readRequirement(a nativeWorkspaceArguments) (any, error) {
	document := t.material.Input.RequirementDocument
	if a.Material != 0 {
		if a.Material > len(t.material.Input.Materials) {
			return nil, fmt.Errorf("material 超出范围，共 %d 份附件", len(t.material.Input.Materials))
		}
		material := t.material.Input.Materials[a.Material-1]
		document.Path, document.Content, document.ContentDigest = material.Path, material.Content, material.Revision
	}
	content, sourceLines, err := worker.MaterialSourceProjection(t.material.Input, document.Path, document.Content)
	if err != nil {
		return nil, err
	}
	lines := textLines(content)
	if count := len(sourceLines); count > 0 && sourceLines[count-1] == count {
		sourceLines = nil
	}
	page, err := pageOf(len(lines), a.From, a.To, pageContentLimit, func(item int) int {
		size := jsonSize(lines[item-1])
		if sourceLines != nil {
			size += jsonSize(sourceLines[item-1])
		}
		return size
	})
	if err != nil {
		return nil, err
	}
	number, err := t.publishMaterial(document.Path, content)
	result := map[string]any{"read": number, "path": document.Path, "contentDigest": document.ContentDigest, "lines": lines[page.from-1 : page.to]}
	if sourceLines != nil {
		result["sourceLines"] = sourceLines[page.from-1 : page.to]
	}
	return page.describe(result), err
}

func (t *nativeWorkspaceTools) publishMaterial(path, content string) (int, error) {
	if path == t.material.Input.RequirementDocument.Path {
		return t.publish(nativeToolFact{Kind: "requirement", Content: []byte(content)})
	}
	return t.publish(nativeToolFact{Kind: "material", Paths: []string{path}, Content: []byte(content)})
}

// comparedFile is one changed file of an issued comparison. group and slice
// place it in the result.
type comparedFile struct {
	group, slice string
	facts        map[string]any
	sides        []comparedSide
}

type comparedSide struct {
	name  string
	path  string
	body  []byte
	lines []string
}

// comparedItem is a changed file, one side of it, or one line of a side.
type comparedItem struct {
	file, side, line int
	size             int
}

// compareWorkspace compares workspace files with their frozen source.
func (t *nativeWorkspaceTools) compareWorkspace(a nativeWorkspaceArguments) (any, error) {
	files, err := t.comparedFiles(a)
	if err != nil {
		return nil, err
	}
	// {"before":{"read":10000,"from":10000,"lines":[]}}
	const sideSize = 50
	var items []comparedItem
	for i, file := range files {
		items = append(items, comparedItem{file: i, side: -1, size: jsonSize(file.facts)})
		for j, side := range file.sides {
			items = append(items, comparedItem{file: i, side: j, size: sideSize})
			for k, line := range side.lines {
				items = append(items, comparedItem{file: i, side: j, line: k + 1, size: jsonSize(line)})
			}
		}
	}
	page, err := pageOf(len(items), a.From, a.To, pageContentLimit, func(item int) int { return items[item-1].size })
	if err != nil {
		return nil, err
	}
	result := map[string]any{"changes": []any{}}
	slicesByID := map[string]map[string]any{}
	var change, content map[string]any
	previous := comparedItem{file: -1}
	for _, item := range items[page.from-1 : page.to] {
		file := files[item.file]
		if item.file != previous.file {
			change = maps.Clone(file.facts)
			owner := result
			if file.slice != "" {
				if slicesByID[file.slice] == nil {
					slicesByID[file.slice] = map[string]any{"slice": file.slice}
					result["slices"] = append(listOf(result["slices"]), slicesByID[file.slice])
				}
				owner = slicesByID[file.slice]
			}
			owner[file.group] = append(listOf(owner[file.group]), change)
		}
		if item.side >= 0 && (item.file != previous.file || item.side != previous.side) {
			side := file.sides[item.side]
			number, err := t.publishRead(side.path, side.body)
			if err != nil {
				return nil, err
			}
			content = map[string]any{"read": number}
			if side.lines == nil {
				content["bytes"] = len(side.body)
			} else {
				content["from"], content["lines"] = max(item.line, 1), []string{}
			}
			change[side.name] = content
		}
		if item.line > 0 {
			content["lines"] = append(content["lines"].([]string), file.sides[item.side].lines[item.line-1])
		}
		previous = item
	}
	return page.describe(result), nil
}

// comparedFiles reads the native versions issued to this duty.
func (t *nativeWorkspaceTools) comparedFiles(a nativeWorkspaceArguments) ([]comparedFile, error) {
	input := t.material.Input
	validation := input.Validation
	if validation.Workspace == nil {
		return nil, fmt.Errorf("action has no issued native comparison")
	}
	gate := validation.Gate
	previous, base, head := "", "", ""
	switch observation := validation.Observation; {
	case observation != nil && a.Section == "scopes":
		if a.Entry > len(observation.Scopes) {
			return nil, fmt.Errorf("scopes 共 %d 项", len(observation.Scopes))
		}
		scope := observation.Scopes[a.Entry-1]
		if scope.BaselineCandidate == nil {
			return nil, fmt.Errorf("selected observation scope has no original approved candidate")
		}
		base, head = scope.BaselineCandidate.Identity, observation.Candidate.Identity
		gate = nil
	case observation != nil && a.Section == "gateImpacts":
		if a.Entry > len(observation.GateImpacts) {
			return nil, fmt.Errorf("gateImpacts 共 %d 项", len(observation.GateImpacts))
		}
		impact := observation.GateImpacts[a.Entry-1]
		gate, previous = impact.Range, impact.Previous.Identity
		if gate == nil || previous == "" {
			return nil, fmt.Errorf("selected gate impact has no original approved candidate")
		}
	case observation != nil:
		return nil, fmt.Errorf("section 填 scopes 或 gateImpacts")
	case gate == nil:
		base, head = validation.ReviewBase, validation.ReviewArtifact.Identity
	}
	if gate != nil {
		base, head = gate.BaseSnapshot, gate.Candidate.Identity
	}
	if base == "" || head == "" {
		return nil, fmt.Errorf("action has no issued native comparison")
	}

	resource := validation.Workspace
	native := vcs.NewNative(resource.Path, input.VCS, nil).WithRuntimeFiles(t.runtimeFiles).At(resource.Path, resource.Handle)
	var files []comparedFile
	compare := func(group, slice, base, head string) error {
		rows, err := native.CompareSnapshots(base, head)
		if err != nil {
			return err
		}
		for _, row := range rows {
			file := comparedFile{group: group, slice: slice, facts: map[string]any{"path": row.Path, "kind": row.Kind}}
			if gate != nil && testOwnedPath(row.Path, gate.TestOwnedPaths) {
				file.facts["testOwned"] = true
				files = append(files, file)
				continue
			}
			file.facts["baseMode"], file.facts["mode"] = row.BaseMode, row.Mode
			for _, side := range []struct {
				name, mode, metadataKey, metadata string
				body                              []byte
			}{{"before", row.BaseMode, "baseMetadata", row.BaseMetadata, row.BaseContent}, {"after", row.Mode, "metadata", row.Metadata, row.Content}} {
				if side.metadata != "" {
					var metadata map[string]any
					if err := json.Unmarshal([]byte(side.metadata), &metadata); err != nil {
						return err
					}
					delete(metadata, "content")
					if len(metadata) > 0 {
						file.facts[side.metadataKey] = metadata
					}
				}
				if side.mode == "" || side.mode == "000000" {
					continue
				}
				compared := comparedSide{name: side.name, path: row.Path, body: side.body}
				if utf8.Valid(side.body) {
					compared.lines = textLines(string(side.body))
				}
				file.sides = append(file.sides, compared)
			}
			files = append(files, file)
		}
		return nil
	}
	if err := compare("changes", "", base, head); err != nil {
		return nil, err
	}
	if previous != "" {
		if err := compare("changesSincePrevious", "", previous, head); err != nil {
			return nil, err
		}
	}
	if gate != nil {
		for _, span := range gate.Slices {
			if err := compare("changes", span.SliceID, span.BaseSnapshot, span.Snapshot); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// searchWorkspace searches workspace files.
func (t *nativeWorkspaceTools) searchWorkspace(a nativeWorkspaceArguments, relative string) (any, error) {
	path, err := t.path(relative, true)
	if err != nil {
		return nil, err
	}
	type matchFile struct {
		path  string
		lines []map[string]any
	}
	var files []matchFile
	err = filepath.WalkDir(path, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(t.workspace, path)
		if err != nil {
			return err
		}
		visible, err := t.path(rel, true)
		if err != nil {
			var hidden workspacePathHidden
			if !errors.As(err, &hidden) && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := os.Stat(visible)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		body, err := os.ReadFile(visible)
		if err != nil {
			return err
		}
		if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
			return nil
		}
		var lines []map[string]any
		for i, line := range textLines(string(body)) {
			if strings.Contains(line, a.Query) {
				lines = append(lines, map[string]any{"line": i + 1, "text": line})
			}
		}
		if len(lines) > 0 {
			files = append(files, matchFile{rel, lines})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.path
	}
	listing, err := t.publish(nativeToolFact{Kind: "listing", Paths: paths})
	if err != nil {
		return nil, err
	}
	matches := []map[string]any{}
	for i, file := range files {
		for _, line := range file.lines {
			line["entry"], line["path"] = i+1, file.path
			matches = append(matches, line)
		}
	}
	page, err := pageOf(len(matches), 0, 0, pageContentLimit, func(item int) int { return jsonSize(matches[item-1]) })
	if err != nil {
		return nil, err
	}
	result := map[string]any{"listing": listing, "matches": matches[:page.to]}
	if rest := len(matches) - page.to; rest > 0 {
		result["note"] = fmt.Sprintf("还有 %d 处没有列出。用更具体的 query，或填 listing、entry 缩小范围。", rest)
	}
	return result, nil
}

// listWorkspace lists a workspace directory.
func (t *nativeWorkspaceTools) listWorkspace(a nativeWorkspaceArguments, relative string) (any, error) {
	path, err := t.path(relative, true)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	choices := make([]any, 0, len(entries))
	for _, entry := range entries {
		name := filepath.Join(relative, entry.Name())
		if !t.visible(name, resolveNativePath(filepath.Join(t.workspace, name))) {
			continue
		}
		paths = append(paths, name)
		choice := map[string]any{"entry": len(paths), "name": entry.Name(), "directory": entry.IsDir()}
		if t.testOwned(name) {
			choice["testOwned"] = true
		}
		choices = append(choices, choice)
	}
	page, err := pageOf(len(choices), a.From, 0, pageContentLimit, func(item int) int { return jsonSize(choices[item-1]) })
	if err != nil {
		return nil, err
	}
	number, err := t.publish(nativeToolFact{Kind: "listing", Paths: paths})
	return page.describe(map[string]any{"listing": number, "entries": choices[page.from-1 : page.to]}), err
}

// readWorkspaceFile reads a listed workspace file.
func (t *nativeWorkspaceTools) readWorkspaceFile(a nativeWorkspaceArguments, relative string) (any, error) {
	path, err := t.path(relative, true)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	result, limit := map[string]any{}, pageContentLimit
	if strings.HasSuffix(relative, "_test.go") && a.From <= 1 {
		if symbols, parseErr := qa.GoTestSymbols(relative, body); parseErr == nil {
			choices := make([]map[string]any, 0, len(symbols))
			for index, symbol := range symbols {
				choices = append(choices, map[string]any{"symbol": index + 1, "name": symbol})
			}
			result["testSymbols"] = choices
			limit -= jsonSize(choices)
		}
	}
	page, lines, err := pageLines(textLines(string(body)), a.From, a.To, limit)
	if err != nil {
		return nil, err
	}
	result["lines"] = lines
	result["read"], err = t.publishRead(relative, body)
	return page.describe(result), err
}

// replaceRange replaces a line range or copies one between files.
func (t *nativeWorkspaceTools) replaceRange(ctx context.Context, raw json.RawMessage, a nativeWorkspaceArguments) (any, error) {
	if a.Action == "copy-range" {
		if a.Content != "" {
			return nil, fmt.Errorf("copy-range takes original read bytes, not supplied content")
		}
		source, err := t.fact(a.SourceRead, "read")
		if err != nil {
			return nil, err
		}
		path, err := t.path(source.Paths[0], true)
		if err != nil {
			return nil, err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(body, source.Content) {
			return nil, fmt.Errorf("source changed after the selected read")
		}
		lines := textLines(string(source.Content))
		if a.SourceFrom < 1 || a.SourceTo < a.SourceFrom || a.SourceTo > len(lines) {
			return nil, fmt.Errorf("select source lines from the original read")
		}
		a.Content = strings.Join(lines[a.SourceFrom-1:a.SourceTo], "")
	}
	if t.readOnly {
		return nil, fmt.Errorf("issued action is read-only")
	}
	fact, err := t.fact(a.Read, "read")
	if err != nil {
		return nil, err
	}
	path, err := t.path(fact.Paths[0], true)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(body, fact.Content) {
		return nil, fmt.Errorf("file changed after the selected read; read its current contents")
	}
	lines := textLines(string(fact.Content))
	empty := len(lines) == 0 && a.From == 1 && a.To == 0
	if !empty && (a.From < 1 || a.To < a.From-1 || a.From > len(lines)+1 || a.To > len(lines)) {
		return nil, fmt.Errorf("select a line range from the original read")
	}
	result := a.Content
	if !empty {
		result = strings.Join(lines[:a.From-1], "") + a.Content + strings.Join(lines[a.To:], "")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return t.edit(ctx, raw, []string{path}, func() (any, error) {
		return map[string]any{"written": true}, os.WriteFile(path, []byte(result), info.Mode().Perm())
	})
}

// setExecutable changes a selected file's executable bit.
func (t *nativeWorkspaceTools) setExecutable(ctx context.Context, raw json.RawMessage, a nativeWorkspaceArguments, relative string) (any, error) {
	if a.Executable == nil || (a.Listing == 0 && a.Read == 0) || a.Content != "" || a.Name != "" {
		return nil, fmt.Errorf("executable selects an original file and a boolean")
	}
	if a.Read != 0 {
		fact, err := t.fact(a.Read, "read")
		if err != nil {
			return nil, err
		}
		relative = fact.Paths[0]
	}
	path, err := t.path(relative, true)
	if err != nil {
		return nil, err
	}
	if t.readOnly {
		return nil, fmt.Errorf("issued action is read-only")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("executable selects a regular file")
	}
	mode := info.Mode() &^ 0111
	if *a.Executable {
		mode |= 0111
	}
	return t.edit(ctx, raw, []string{path}, func() (any, error) { return map[string]any{"executable": *a.Executable}, os.Chmod(path, mode) })
}

// createEntry creates a file or directory.
func (t *nativeWorkspaceTools) createEntry(ctx context.Context, raw json.RawMessage, a nativeWorkspaceArguments, relative string) (any, error) {
	if t.readOnly {
		return nil, fmt.Errorf("issued action is read-only")
	}
	parent, err := t.path(relative, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(parent)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || a.Name == "" || filepath.Base(a.Name) != a.Name || a.Name == "." || a.Name == ".." {
		return nil, fmt.Errorf("new name must be a filename in the selected directory")
	}
	path, err := t.path(filepath.Join(relative, a.Name), false)
	if err != nil {
		return nil, err
	}
	if a.Action == "mkdir" {
		return t.edit(ctx, raw, []string{path}, func() (any, error) {
			return map[string]any{"created": true}, os.Mkdir(path, 0755)
		})
	}
	mode := os.FileMode(0644)
	if a.Executable != nil && *a.Executable {
		mode |= 0111
	}
	return t.edit(ctx, raw, []string{path}, func() (any, error) {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return nil, err
		}
		_, err = file.WriteString(a.Content)
		closeErr := file.Close()
		if err != nil {
			return nil, err
		}
		return map[string]any{"written": true}, closeErr
	})
}

// copyOrMove copies or moves a selected entry.
func (t *nativeWorkspaceTools) copyOrMove(ctx context.Context, raw json.RawMessage, a nativeWorkspaceArguments, relative string) (any, error) {
	if t.readOnly {
		return nil, fmt.Errorf("issued action is read-only")
	}
	if a.Listing == 0 {
		return nil, fmt.Errorf("file transfer selects an original published entry")
	}
	if a.Name == "" {
		a.Name = filepath.Base(relative)
	}
	if a.Content != "" || filepath.Base(a.Name) != a.Name || a.Name == "." || a.Name == ".." {
		return nil, fmt.Errorf("file transfer supplies only a new filename and original selections")
	}
	targetRelative := "."
	if a.TargetListing != 0 {
		fact, err := t.fact(a.TargetListing, "listing")
		if err != nil {
			return nil, err
		}
		if a.TargetEntry < 1 || a.TargetEntry > len(fact.Paths) {
			return nil, fmt.Errorf("target selects an entry from the original listing")
		}
		targetRelative = fact.Paths[a.TargetEntry-1]
	} else if a.TargetEntry != 0 {
		return nil, fmt.Errorf("target entry requires its original listing")
	}
	targetDirectory, err := t.path(targetRelative, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(targetDirectory)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("target must be a workspace directory")
	}
	target, err := t.path(filepath.Join(targetRelative, a.Name), false)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("target already exists")
	}
	source, err := t.path(relative, a.Action == "copy")
	if err != nil {
		return nil, err
	}
	info, err = os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() && !(a.Action == "move" && info.Mode()&os.ModeSymlink != 0) {
		return nil, fmt.Errorf("file transfer selects a file, not a directory")
	}
	if a.Action == "move" {
		return t.edit(ctx, raw, []string{source, target}, func() (any, error) {
			return map[string]any{"moved": true}, os.Rename(source, target)
		})
	}
	body, err := os.ReadFile(source)
	if err != nil {
		return nil, err
	}
	return t.edit(ctx, raw, []string{target}, func() (any, error) {
		file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return nil, err
		}
		_, err = file.Write(body)
		closeErr := file.Close()
		if err != nil {
			return nil, err
		}
		return map[string]any{"copied": true}, closeErr
	})
}

// removeEntry removes a selected entry.
func (t *nativeWorkspaceTools) removeEntry(ctx context.Context, raw json.RawMessage, a nativeWorkspaceArguments, relative string) (any, error) {
	if t.readOnly || a.Listing == 0 {
		return nil, fmt.Errorf("removal requires a writable action and published entry")
	}
	path, err := t.path(relative, false)
	if err != nil {
		return nil, err
	}
	return t.edit(ctx, raw, []string{path}, func() (any, error) {
		return map[string]any{"removed": true}, os.Remove(path)
	})
}

func (t *nativeWorkspaceTools) applyBusinessContext(input workflow.WorkerInput) error {
	readOnly, err := worker.ReadOnly(input)
	if err != nil {
		return err
	}
	material := *t.material
	material.Input, material.ReadOnly = input, readOnly
	t.material, t.readOnly = &material, readOnly
	return nil
}

// readContext reads the business material of the duty. Without a section it
// continues through everything that the duty has to read.
func (t *nativeWorkspaceTools) readContext(a nativeWorkspaceArguments) (any, error) {
	input := t.material.Input
	sections, err := worker.ContextSections(input)
	if err != nil {
		return nil, err
	}
	if a.Section == "" {
		if a.Entry != 0 || a.Record != 0 {
			return nil, fmt.Errorf("填 entry 或 record 时须同时填 section")
		}
		text, onDemand, err := worker.RequiredContext(sections)
		if err != nil {
			return nil, err
		}
		page, lines, err := pageLines(textLines(text), a.From, a.To, pageContentLimit)
		if err != nil {
			return nil, err
		}
		result := map[string]any{"lines": lines}
		if page.to == page.total {
			result["onDemand"] = onDemand
		}
		return page.describe(result), nil
	}
	entries, ok := sections[a.Section]
	if !ok {
		return nil, fmt.Errorf("材料中没有 %s 段，可读的段：%s", a.Section, strings.Join(slices.Sorted(maps.Keys(sections)), "、"))
	}
	if a.Entry > len(entries) || a.Entry > 0 && entries[a.Entry-1] == nil || a.Entry == 0 && a.Record != 0 {
		return nil, fmt.Errorf("entry 须是 %s 段中已有的条目，共 %d 项", a.Section, len(entries))
	}
	if a.Entry > 0 {
		if stream, ok := entries[a.Entry-1].(worker.ContextStreams); ok && a.Record != 0 {
			return t.readContextStream(a, stream)
		}
	}
	values := make([]any, len(entries))
	for index, value := range entries {
		if value == nil || a.Entry != 0 && a.Entry != index+1 {
			continue
		}
		if values[index], err = contextValue(input, a, index, value); err != nil {
			return nil, err
		}
	}
	text, err := worker.RenderContext(a.Section, values)
	if err != nil {
		return nil, err
	}
	page, lines, err := pageLines(textLines(text), a.From, a.To, pageContentLimit)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"lines": lines}
	if a.Section == "materials" && a.Entry != 0 {
		material := input.Materials[a.Entry-1]
		if material.Content != "" && worker.QACommandAttachment(input, material.Path) {
			read, err := t.publishMaterial(material.Path, material.Content)
			if err != nil {
				return nil, err
			}
			result["stdin"] = map[string]any{"read": read, "from": 1, "to": len(textLines(material.Content))}
			result["contentDigest"] = material.Revision
		}
	}
	return page.describe(result), nil
}

// readContextStream pages one original text. An input that the duty may submit
// again carries its complete selection.
func (t *nativeWorkspaceTools) readContextStream(a nativeWorkspaceArguments, stream worker.ContextStreams) (any, error) {
	text, ok := stream[a.Record]
	if !ok {
		return nil, fmt.Errorf("record 须是 %s 第 %d 项中已有的编号", a.Section, a.Entry)
	}
	all := textLines(text)
	page, lines, err := pageLines(all, a.From, a.To, pageContentLimit)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"lines": lines}
	if worker.QACommandInput(t.material.Input, a.Section) {
		number, err := t.publish(nativeToolFact{Kind: "stdin", Content: []byte(text)})
		if err != nil {
			return nil, err
		}
		result["stdin"] = map[string]any{"read": number, "from": 1, "to": len(all)}
	}
	return page.describe(result), nil
}

// contextValue resolves the entries whose content stays in original records.
func contextValue(input workflow.WorkerInput, a nativeWorkspaceArguments, index int, value any) (any, error) {
	if stream, ok := value.(worker.ContextStreams); ok {
		return map[string]any{"records": slices.Sorted(maps.Keys(stream))}, nil
	}
	if !sourceContextSection(a.Section) {
		if a.Record != 0 {
			return nil, fmt.Errorf("%s 段没有 record", a.Section)
		}
		return value, nil
	}
	source, public := index, false
	if a.Section == "toolCalls" {
		source, public = index/2, index%2 == 1
	}
	return workerSourceRecords(input.SourceRefs[source], a.Section, a.Record, public)
}

// Semantic submissions are original tool evidence, scoped to this invocation.
type semanticContractRejection struct {
	RequirementRejected bool `json:"requirementRejected"`
}

func rejectSemanticContract(err error) (any, error) {
	return semanticContractRejection{RequirementRejected: true}, err
}

func (t *nativeWorkspaceTools) submitSemantics(raw json.RawMessage, turnID string) (any, error) {
	value, err := decodeUniqueKeys(raw)
	if err != nil {
		return rejectSemanticContract(err)
	}
	if _, ok := value.(map[string]any); !ok {
		return rejectSemanticContract(fmt.Errorf("semantic submission requires an object"))
	}
	if err := verifyNativeInput(t.directory); err != nil {
		return nil, err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	for i := len(t.facts) - 1; i >= 0; i-- {
		fact := t.facts[i]
		if fact.Kind == "semantics" && fact.Job == t.directory && fact.RequestDigest == t.requestDigest && fact.TurnID == turnID && bytes.Equal(fact.Content, body) {
			return map[string]any{"submitted": true, "fact": i + 1}, nil
		}
	}
	submission := nativeToolFact{Kind: "semantics", Content: body, TurnID: turnID}
	if t.material != nil {
		input := t.material.Input
		submission.SourceResult = worker.SubmissionSource(input)
		if getOf(value, "blockingFact") == workflow.BlockingHostPermissionDenied && t.hostWorker && !worker.NativeCommands(input.Handler) {
			refused, err := worker.ManagedToolJustRefused(t.directory)
			if err != nil {
				return nil, err
			}
			if refused {
				return rejectSemanticContract(errors.New(worker.ManagedToolInstructions(input.Handler)))
			}
		}
		complete := body
		merged, err := worker.MergeReview(input, t.previousReview(), body)
		if err != nil {
			return nil, err
		}
		if merged != nil {
			complete = merged
			if submission.Review, err = t.publish(nativeToolFact{Kind: "review", Content: merged, TurnID: turnID}); err != nil {
				return nil, err
			}
		}
		submission.Paths, err = t.access.CheckSubmission(input, complete, workerLocationFacts(t.facts))
		var rejection worker.SubmissionRejection
		if errors.As(err, &rejection) {
			if merged != nil {
				err = fmt.Errorf("%w\n%s", err, worker.KeptReviewNotice)
			}
			return rejectSemanticContract(err)
		} else if err != nil {
			return nil, err
		}
	}
	for _, fact := range t.facts {
		if fact.Kind == "semantics" && fact.Job == t.directory && fact.RequestDigest == t.requestDigest && fact.TurnID == turnID && fact.SourceResult == submission.SourceResult {
			return nil, fmt.Errorf("current invocation already submitted different semantics")
		}
	}
	number, err := t.publish(submission)
	return map[string]any{"submitted": true, "fact": number}, err
}

// projectedSchemas declares the tools of an independent execution. They depend
// on the duty alone, so the executions that continue it declare the same ones.
func (t *nativeWorkspaceTools) projectedSchemas(input *workflow.WorkerInput) ([]any, error) {
	if input != nil {
		if err := t.applyBusinessContext(*input); err != nil {
			return nil, err
		}
	}
	return t.schemasFor(nativeSemanticTool)
}

func (t *nativeWorkspaceTools) schemasFor(semanticTool string) ([]any, error) {
	schema := map[string]any{"type": "object"}
	if t.material != nil {
		var err error
		if schema, err = worker.ResultSchema(t.material.Input); err != nil {
			return nil, err
		}
	}
	workspace := t.workspaceDeclaration()
	tools := []any{workspace, map[string]any{"name": semanticTool, "description": "提交本职责的结果或阶段进度。程序负责绑定身份和已接纳的进度。普通回复只作说明，不算提交。", "inputSchema": schema}}
	if t.offersControllerCommand() {
		description := "Run a shell command in the issued workspace through the controlling host. Returns the original host result."
		if !t.handsOffCommands() {
			shell, _ := confinedShell()
			description = "Run a " + shell + " command in the issued workspace inside the controlling host's sandbox. Returns its exit code and output."
		}
		command := map[string]any{"name": nativeCommandTool, "description": description,
			"inputSchema": map[string]any{"type": "object", "required": []string{"command"}, "additionalProperties": false,
				"properties": map[string]any{"command": map[string]any{"type": "string", "minLength": 1}}}}
		implementation, err := nativeImplementationFor(t.provider)
		if err != nil {
			return nil, err
		}
		if binding := implementation.controllerInput; binding != nil && binding.hookField != "" && t.handsOffCommands() {
			declareNativeControllerHookField(command, binding.hookField)
			if t.controllerEditChecks {
				declareNativeControllerHookField(workspace, binding.hookField)
			}
		}
		tools = append(tools, command)
	}
	return tools, nil
}

func declareNativeControllerHookField(tool map[string]any, name string) {
	schema := tool["inputSchema"].(map[string]any)
	schema["properties"].(map[string]any)[name] = map[string]any{"type": "string", "description": "Set by the original host tool hook."}
}

// WorkerToolDeclarations renders the tools of a child of the main conversation
// for its first prompt, from the request that its execution signs.
func WorkerToolDeclarations(request []byte, material worker.Material) (string, error) {
	issued, err := decodeNativeJSON(request)
	if err != nil {
		return "", err
	}
	tools, err := nativeWorkspaceToolsFor("", issued, "")
	if err != nil {
		return "", err
	}
	tools.hostWorker = true
	if err := tools.setIssuedMaterial(material); err != nil {
		return "", err
	}
	declarations, err := tools.schemasFor(hostWorkerSubmitOperation)
	if err != nil {
		return "", err
	}
	declarations = append(declarations, map[string]any{"name": hostWorkerInputOperation, "description": "请用户回答问题。", "inputSchema": HostWorkerInputSchema()})
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	for _, declaration := range declarations {
		if err := encoder.Encode(declaration); err != nil {
			return "", err
		}
	}
	return text.String(), nil
}

// NativeTools serves only MCP's handshake, discovery and tool-call methods.
// The signed native request supplies physical execution parameters.
func NativeTools(directory string, in io.Reader, out, errout io.Writer, services ExecutionServices) int {
	tools, request, err := openNativeWorkspaceTools(directory, services)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	// Each declaration projects current material into its own view of the issued request.
	issued := *tools
	declare := func() ([]any, error) {
		declaration := issued
		declaration.hostWorker = isHostExecution(directory, services)
		input, err := declaration.loadIssuedMaterial(request, true)
		if err != nil {
			return nil, err
		}
		return declaration.projectedSchemas(input)
	}
	implementation, _ := nativeImplementationFor(tools.provider)
	provider, _ := host.Lookup(tools.provider)
	// The service's termination cancels its calls, which settle their owned
	// jobs before the service exits.
	signalled, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return serveTools(signalled, in, out, errout, declare, func(ctx context.Context, name string, arguments json.RawMessage, _ func(any) error, metadata json.RawMessage) (any, error) {
		var origin struct {
			CallID string `json:"formal-gates/native-call"`
		}
		_ = json.Unmarshal(metadata, &origin)
		tools.callID = origin.CallID
		bindingRequired := tools.handsOffCommands() && (name == nativeCommandTool || name == nativeWorkspaceTool && tools.controllerEditChecks)
		var turn string
		var boundSource bool
		if binding := implementation.controllerInput; bindingRequired && binding != nil {
			var err error
			arguments, turn, tools.callID, err = binding.bind(ctx, directory, name, metadata, arguments)
			if err != nil {
				return nil, err
			}
			boundSource = true
		} else if bindingRequired {
			caller, err := host.ReadCall(metadata, nil)
			if err != nil {
				return nil, err
			}
			if caller.Provider == provider.ID && caller.CallID != "" {
				tools.callID = caller.CallID
			}
		}
		if turn == "" && implementation.toolTurn != nil {
			var err error
			turn, err = implementation.toolTurn(ctx, directory, name, metadata, "")
			if err != nil {
				return nil, err
			}
		}
		if name == nativeCommandTool {
			return tools.invokeNativeCommand(ctx, boundSource || turn != "", arguments)
		}
		return tools.invokeCall(ctx, name, arguments, turn)
	}, tools.recordCall, true, nil)
}

// mcpFrame is one decoded inbound message on the transport.
type mcpFrame struct {
	Raw           json.RawMessage
	ID            json.RawMessage
	Method        string
	RequestID     json.RawMessage
	Result        json.RawMessage
	Error         json.RawMessage
	Params        json.RawMessage
	scope         string
	scopeResolved bool
	tool          *mcpToolCall
}

type mcpToolCall struct {
	Name             string          `json:"name"`
	Arguments        json.RawMessage `json:"arguments"`
	Metadata         json.RawMessage `json:"_meta"`
	progressToken    json.RawMessage
	relatedRequestID json.RawMessage
	controlRelation  nativeControlRelation
	nativeChildStart bool
	caller           host.Call
	operation        string
	err              error
	callerErr        error
}

func (frame *mcpFrame) readToolCall() *mcpToolCall {
	if frame.tool == nil {
		frame.tool = &mcpToolCall{}
		frame.tool.err = json.Unmarshal(frame.Params, frame.tool)
		if frame.tool.err == nil {
			var arguments struct {
				Operation string
				Source    json.RawMessage
			}
			if len(frame.tool.Arguments) != 0 {
				if json.Unmarshal(frame.tool.Arguments, &arguments) != nil {
					arguments.Operation, arguments.Source = "", nil
				}
			}
			frame.tool.operation = arguments.Operation
			source, err := host.DecodeCallSource(arguments.Source)
			if err == nil {
				frame.tool.caller, err = host.ReadCall(frame.tool.Metadata, source)
			}
			frame.tool.callerErr = err
			var metadata struct {
				ProgressToken    json.RawMessage `json:"progressToken"`
				RelatedRequestID json.RawMessage `json:"formal-gates/related-request-id"`
				NativeChildStart bool            `json:"formal-gates/native-child-start"`
			}
			_ = json.Unmarshal(frame.tool.Metadata, &metadata)
			frame.tool.progressToken = metadata.ProgressToken
			frame.tool.nativeChildStart = metadata.NativeChildStart
			if len(metadata.RelatedRequestID) != 0 && metadata.RelatedRequestID[0] == '{' {
				_ = json.Unmarshal(metadata.RelatedRequestID, &frame.tool.controlRelation)
			} else {
				frame.tool.relatedRequestID = metadata.RelatedRequestID
			}
		}
	}
	return frame.tool
}

// Form collects input on the original requesting MCP connection. Content exposes
// logical fields; RawContent retains the wire response before normalization.
// The caller validates business fields before applying any operation.
type Form struct {
	Message         string
	RequestedSchema map[string]any
	Questions       []FormChoiceText
	Checklists      []FormChecklist `json:"-"`
	Note            string          `json:"-"` // The field that keeps text a page's own question has no field for.
	page            bool            // One question of a form asked page by page.
	RequestMaterial string          `json:"-"` // Original worker request directory for display receipts.
	ReopenCount     int             `json:"-"` // Each explicit reopen requires a fresh display.
	OnAnswerQueued  func() error    `json:"-"` // The relay invokes this only for this form's queued business answer.
	RequestID       string
	RawContent      json.RawMessage
	Content         json.RawMessage
	Action          string
	// HostAction retains the original MCP action even when validation rejects it.
	HostAction        string
	UnacceptedContent json.RawMessage
	waitContext       context.Context // Ends this form's native wait and withdraws it.
}

// ConfirmationNoteField defines the optional note shared by workflow forms and
// terminal questions.
func ConfirmationNoteField() map[string]any {
	return map[string]any{"type": "string", "title": "说明（选填）", "description": "可留空。只供参考，不改变所选结果。"}
}

// ConfirmationForm collects one decision with an independent optional note.
func ConfirmationForm(message string) Form {
	return Form{Message: strings.TrimSpace(message), RequestedSchema: map[string]any{
		"type": "object", "x-formal-gates-confirmation": true,
		"properties": map[string]any{"reason": ConfirmationNoteField()},
		"required":   []string{},
	}}
}

func (form *Form) IsConfirmation() bool {
	return form.RequestedSchema["x-formal-gates-confirmation"] == true
}

type contextualConfirmation struct {
	context context.Context
	value   any
}

// ConfirmationWithContext keeps the original requesting connection and value,
// while limiting its native wait to the current consumer's lifetime.
func ConfirmationWithContext(ctx context.Context, confirm func(any) error) func(any) error {
	return func(value any) error {
		if form, ok := value.(*Form); ok {
			form.waitContext = ctx
			return confirm(form)
		}
		return confirm(contextualConfirmation{context: ctx, value: value})
	}
}

// toolCall keeps cancellation and completion tied to the original request.
// name and session identify an observation a newer call may take over; duty
// is what the call currently waits on, for its progress notifications.
type toolCall struct {
	id               json.RawMessage
	relatedRequestID json.RawMessage
	nativeChildStart json.RawMessage
	done             <-chan struct{}
	connectionDone   <-chan struct{}
	afterReply       func(error, error)

	cancel       context.CancelCauseFunc
	name         string
	session      string
	caller       host.Call
	scope        string
	earlyReplies map[string]mcpFrame
	foreignReply bool
	confirming   chan struct{}
	// slotFree retains the original call's control-slot qualification.
	slotFree bool
	// takeover waits for this observation to finish before its replacement starts.
	takeover *mcpFrame
	duty     atomic.Pointer[string]
}

// observationTool is the tool whose call only continues and observes the
// original workflow consumer; a newer call of it from the same session takes
// over the older one.
const observationTool = "drive"

// errObservationTakenOver ends an observation a newer call took over. Only the
// wait ends: issued native executions keep running and are observed again.
var errObservationTakenOver = errors.New("a newer drive call from the same session took over this observation; the native execution continues and that call observes it")

// progressInterval is how often a long tool call tells a host that asked for
// progress that it is still working.
const progressInterval = time.Minute

type dutyKey struct{}

type nativeChildStartCaller struct{}

// WithNativeChildStartCaller retains the call selected by the application even
// when dispatch runs on a consumer shared with other callers.
func WithNativeChildStartCaller(ctx, caller context.Context) context.Context {
	if caller != nil {
		if call, _ := caller.Value(dutyKey{}).(*toolCall); call != nil {
			return context.WithValue(ctx, nativeChildStartCaller{}, call)
		}
	}
	return ctx
}

// NativeChildStartReady reports whether the original root call can supply its
// current tool authority for a new child.
func NativeChildStartReady(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	call, _ := ctx.Value(dutyKey{}).(*toolCall)
	if call == nil || len(call.nativeChildStart) == 0 {
		return false
	}
	select {
	case <-call.done:
		return false
	default:
		return true
	}
}

// NativeCall returns the same original calling facts used to route this request.
func NativeCall(ctx context.Context) (host.Call, bool) {
	if call, ok := ctx.Value(dutyKey{}).(*toolCall); ok {
		return call.caller, true
	}
	return host.Call{}, false
}

type resolvedWorkflowScopeKey struct{}

// ResolvedWorkflowScope returns the scope used to admit a concurrent tool call.
func ResolvedWorkflowScope(ctx context.Context) (string, bool) {
	scope, resolved := ctx.Value(resolvedWorkflowScopeKey{}).(string)
	return scope, resolved
}

// NoteDuty names what the current serve tool call is waiting on; its progress
// notifications report it. Outside a serve call it does nothing.
func NoteDuty(ctx context.Context, duty string) {
	if call, ok := ctx.Value(dutyKey{}).(*toolCall); ok {
		call.duty.Store(&duty)
	}
}

type toolCallResult struct {
	id          json.RawMessage
	result      map[string]any
	err         error
	responseErr error
	recordErr   error
	afterReply  func(error, error)
}

// HostChannel carries the serve's server-initiated requests to its host: a
// supervisor pings the host through it while the serve blocks, and workflow
// calls dispatch native children and native controls the host advertised.
// Ping fails when no serve holds the channel, the transport is closed, or the
// context expires.
type HostChannel struct {
	initial atomic.Pointer[json.RawMessage]
	forward atomic.Pointer[func(context.Context, string, any) (json.RawMessage, error)]
	App     *MCPApp
	app     atomic.Bool
	// WorkflowScope resolves a public root/run selection through its workflow owner.
	WorkflowScope   func(name string, arguments json.RawMessage, caller host.Call) string
	ping            atomic.Pointer[func(context.Context) error]
	child           atomic.Pointer[func(context.Context, any) (json.RawMessage, error)]
	childProvider   atomic.Pointer[string]
	wakeProvider    atomic.Pointer[string]
	control         atomic.Pointer[func(context.Context, any) (json.RawMessage, error)]
	controlProvider atomic.Pointer[string]
	commandProvider atomic.Pointer[string]
	display         atomic.Pointer[nativeHostCapability]
	confirm         atomic.Pointer[func(context.Context, string, any) error]

	// Closed ends the connection owner before outstanding calls are joined.
	Closed func()
}

const NativeWakeMethod = "formal-gates/wakeParent"
const NativeCommandMethod = "formal-gates/nativeCommand"
const NativeConfirmationDisplay = "formal-gates/confirmation-display"
const NativeConfirmationReceiptTool = "record_confirmation_display"

type nativeHostCapability struct {
	Provider string `json:"provider"`
	Version  int    `json:"version"`
}

// Forward retains the original host as the authority when an upgraded program
// takes over the same connection.
func (p *HostChannel) Forward(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == nativeControlMethod && p.controlProvider.Load() == nil {
		return nil, errNativeControlUnavailable
	}
	if method == NativeCommandMethod && !p.NativeCommandReady(ctx) {
		return nil, fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original live native command source is unavailable")
	}
	if impl := p.forward.Load(); impl != nil {
		return (*impl)(ctx, method, params)
	}
	return nil, io.EOF
}

func (p *HostChannel) NativeCommandReady(ctx context.Context) bool {
	call, _ := ctx.Value(dutyKey{}).(*toolCall)
	provider := p.commandProvider.Load()
	return provider != nil && call != nil && call.caller.Provider == *provider && call.caller.DirectCommands &&
		len(call.relatedRequestID) != 0 && ctx.Err() == nil
}

func (p *HostChannel) Initialization() json.RawMessage {
	if raw := p.initial.Load(); raw != nil {
		return append(json.RawMessage(nil), (*raw)...)
	}
	return nil
}

// MCPApp is a local resource and its tool declarations for the same MCP service.
type MCPApp struct {
	Client    string
	URI, HTML string
	Tools     []any
}

func (p *HostChannel) SupportsMCPApp() bool {
	return p != nil && p.app.Load()
}

func (p *HostChannel) NativeConfirmationDisplayVersion(provider string) int {
	if display := p.display.Load(); display != nil && display.Provider == provider {
		return display.Version
	}
	return 0
}

func (p *HostChannel) SupportsConfirmationDisplay() bool {
	return p != nil && (p.app.Load() || p.display.Load() != nil)
}

func (p *HostChannel) NativeControl(ctx context.Context, request any) (json.RawMessage, error) {
	impl := p.control.Load()
	if impl == nil || p.controlProvider.Load() == nil {
		return nil, errNativeControlUnavailable
	}
	invocation, _ := ctx.Value(dutyKey{}).(*toolCall)
	if invocation == nil || len(invocation.relatedRequestID) == 0 {
		return nil, errNativeControlRequestUnavailable
	}
	arguments, ok := request.(map[string]any)
	if !ok || arguments == nil {
		return nil, errors.New("native control requires object arguments")
	}
	return (*impl)(ctx, arguments)
}

func (p *HostChannel) SupportsForms() bool {
	return p.confirm.Load() != nil
}

// Confirm uses the live connection's form owner, independently of a tools/call.
// The original form encoder and reply decoder also serve foreground questions.
func (p *HostChannel) Confirm(ctx context.Context, scope string, value any) error {
	if impl := p.confirm.Load(); impl != nil {
		return (*impl)(ctx, scope, value)
	}
	return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: the original host connection is unavailable")
}

func (p *HostChannel) SupportsNativeChild(provider string) bool {
	actual := p.childProvider.Load()
	return actual != nil && *actual == provider
}

func (p *HostChannel) SupportsNativeWake(provider string) bool {
	actual := p.wakeProvider.Load()
	return actual != nil && *actual == provider && p.SupportsNativeChild(provider)
}

type nativeStopNotSentError struct{ error }

func (err nativeStopNotSentError) Unwrap() error { return err.error }

func nativeChildBeforeWrite(request any, err error) error {
	if operation, ok := request.(workflow.ExecutionOperation); ok && operation.Kind == workflow.ExecutionStop && operation.StopDelivery != 0 {
		return nativeStopNotSentError{err}
	}
	return err
}

func (p *HostChannel) NativeChild(ctx context.Context, request any) (json.RawMessage, error) {
	if impl := p.child.Load(); impl != nil && p.childProvider.Load() != nil {
		return (*impl)(ctx, request)
	}
	return nil, nativeChildBeforeWrite(request, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: this host connection has not advertised native child dispatch"))
}

func (p *HostChannel) Ping(ctx context.Context) error {
	if impl := p.ping.Load(); impl != nil {
		return (*impl)(ctx)
	}
	return fmt.Errorf("the serve transport is not running")
}

func (p *HostChannel) bind(ping func(context.Context) error) { p.ping.Store(&ping) }
func (p *HostChannel) unbind() {
	p.forward.Store(nil)
	p.initial.Store(nil)
	p.ping.Store(nil)
	p.child.Store(nil)
	p.childProvider.Store(nil)
	p.wakeProvider.Store(nil)
	p.control.Store(nil)
	p.controlProvider.Store(nil)
	p.commandProvider.Store(nil)
	p.display.Store(nil)
	p.confirm.Store(nil)
	p.app.Store(false)
}

// ServeToolsWithContext serves the workflow-control MCP surface with caller
// context and a dedicated reader: while one tool callback runs, the
// dispatcher still answers pings, routes notifications/cancelled by the
// exact original request ID, and replies busy to other tool requests instead
// of queueing workflow control calls behind a long configure. A request
// cancellation cancels only that callback's context; closing stdin (EOF)
// cancels the active call so the owner-facing cleanup runs. A non-nil channel
// stays bound for the serve's lifetime so the caller can probe the host.
func ServeToolsWithContext(ctx context.Context, in io.Reader, out, errout io.Writer, schemas []any, call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error, channel *HostChannel) int {
	return serveTools(ctx, in, out, errout, func() ([]any, error) { return schemas, nil }, call, record, false, channel)
}

func serveTools(ctx context.Context, in io.Reader, out, errout io.Writer, schemas func() ([]any, error), call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error, queueOrdinary bool, channel *HostChannel) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := newMCPServer(ctx, out, errout, schemas, call, record, queueOrdinary, channel)
	go s.readFrames(in)
	go s.resolveScopes()
	if channel != nil {
		forward := s.outboundRequest
		channel.forward.Store(&forward)
		channel.bind(func(ctx context.Context) error {
			_, err := s.outboundRequest(ctx, "ping", nil)
			return err
		})
		dispatchChild := func(ctx context.Context, request any) (json.RawMessage, error) {
			return s.outboundRequest(ctx, "formal-gates/nativeChild", request)
		}
		channel.child.Store(&dispatchChild)
		dispatchControl := func(ctx context.Context, request any) (json.RawMessage, error) {
			return s.outboundRequest(ctx, nativeControlMethod, request)
		}
		channel.control.Store(&dispatchControl)
		defer channel.unbind()
	}
	return s.serve()
}

func newMCPServer(ctx context.Context, out, errout io.Writer, schemas func() ([]any, error), call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error, queueOrdinary bool, channel *HostChannel) *mcpServer {
	return &mcpServer{
		ctx: ctx, errout: errout, schemas: schemas, call: call, record: record, queueOrdinary: queueOrdinary, channel: channel,
		progressInterval: progressInterval,
		scopeRequests:    make(chan mcpFrame), scoped: make(chan mcpFrame), scopePending: map[string]bool{},
		frames: make(chan mcpFrame, 64), decodeDone: make(chan error, 1), encoder: json.NewEncoder(out),
		pendingConfirm: map[string]chan mcpFrame{}, independentCalls: map[string]*toolCall{}, connectionForms: map[*toolCall]struct{}{},
		pendingOutbound: map[string]outboundCall{}, callDone: make(chan toolCallResult, 1),
	}
}

// mcpServer is one MCP serve session: it answers the host's requests, runs one
// workflow-control tool call at a time beside independent calls, and routes
// the host's replies to the confirmations and outbound requests it sent.
type mcpServer struct {
	ctx              context.Context
	errout           io.Writer
	schemas          func() ([]any, error)
	call             func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error)
	record           func(json.RawMessage, any) error
	queueOrdinary    bool
	channel          *HostChannel
	progressInterval time.Duration

	scopeRequests chan mcpFrame
	scoped        chan mcpFrame
	scopeQueue    []mcpFrame
	scopePending  map[string]bool
	frames        chan mcpFrame
	decodeDone    chan error
	writeMu       sync.Mutex
	encoder       *json.Encoder

	formSupported, extendedFormSupported bool
	codexClient                          bool
	pagedForms                           bool // The host shows one field per page.
	confirmationID                       atomic.Int32
	outboundID                           atomic.Int64
	callDone                             chan toolCallResult

	// confirmMu guards the routing state below.
	confirmMu        sync.Mutex
	pendingConfirm   map[string]chan mcpFrame
	transportEOF     bool
	active           *toolCall
	independentCalls map[string]*toolCall
	connectionForms  map[*toolCall]struct{}
	// Physical workspace calls wait for the active operation; workflow waits may take over.
	queued []mcpFrame
	// Server-initiated requests route their replies by their own IDs.
	pendingOutbound map[string]outboundCall
}

type outboundCall struct {
	method  string
	reply   chan mcpFrame
	control *nativeControlTool
}

type nativeControlRelation struct {
	Request json.RawMessage `json:"request"`
	Control string          `json:"control"`
}

type nativeControlTool struct {
	requestID any
	controlID string
	name      string
	arguments map[string]any
	done      <-chan struct{}
}

func nestedNativeControl(ctx context.Context, params any) *nativeControlTool {
	wire, err := json.Marshal(params)
	if err != nil {
		return nil
	}
	value, err := decodeNativeJSON(wire)
	if err != nil {
		return nil
	}
	arguments, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	relation := getOf(arguments["_meta"], relatedRequestKey)
	requestID := getOf(relation, "request")
	controlID, _ := getOf(relation, "control").(string)
	if requestID == nil || controlID == "" {
		return nil
	}
	delete(arguments, "_meta")
	name := "confirm_control"
	if material, _ := arguments["material"].(string); material != "" {
		name = "confirm_native"
	}
	return &nativeControlTool{requestID: requestID, controlID: controlID, name: name, arguments: arguments, done: ctx.Done()}
}

const (
	confirmationIDPrefix = "formal-gates-confirmation-"
	pingIDPrefix         = "formal-gates-ping-"
	requestIDPrefix      = "formal-gates-request-"
)

// Scope lookup runs outside transport routing so host replies remain responsive.
func (s *mcpServer) resolveScopes() {
	for {
		select {
		case frame := <-s.scopeRequests:
			name, _ := callIdentity(frame)
			var params struct{ Arguments json.RawMessage }
			if json.Unmarshal(frame.Params, &params) == nil {
				frame.scope = s.channel.WorkflowScope(name, params.Arguments, frame.readToolCall().caller)
			}
			frame.scopeResolved = true
			select {
			case s.scoped <- frame:
			case <-s.ctx.Done():
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// readFrames decodes the host's messages until EOF or a malformed frame.
func (s *mcpServer) readFrames(in io.Reader) {
	defer close(s.frames)
	decoder := json.NewDecoder(in)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if err != io.EOF {
				s.decodeDone <- err
			}
			return
		}
		var frame mcpFrame
		var decoded struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			s.decodeDone <- err
			return
		}
		frame.ID, frame.Method, frame.Params, frame.Result, frame.Error = decoded.ID, decoded.Method, decoded.Params, decoded.Result, decoded.Error
		if frame.Method == "tools/call" {
			frame.readToolCall()
		}
		if frame.Method == "notifications/cancelled" {
			var cancelled struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(frame.Params, &cancelled)
			frame.RequestID = cancelled.RequestID
		}
		frame.Raw = raw
		select {
		case s.frames <- frame:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *mcpServer) encode(value any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.encoder.Encode(value)
}

const busyConfirmation = "a native confirmation is pending in the host; answer or cancel it there, then retry this request"

func (s *mcpServer) encodeBusy(id json.RawMessage, message string) error {
	return s.encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": message}})
}

// busyMessage names why the waiting call holds the control slot.
func (s *mcpServer) busyMessage(waiting *toolCall, confirming bool) string {
	if confirming {
		return busyConfirmation
	}
	return fmt.Sprintf("the previous %s call is still waiting for its result; retry this request after it returns", waiting.name)
}

// nativeConfirmationPending requires confirmMu to be held.
func (s *mcpServer) nativeConfirmationPending() bool {
	if len(s.pendingConfirm) != 0 {
		return true
	}
	for _, call := range s.pendingOutbound {
		if call.method == nativeControlMethod {
			return true
		}
	}
	return false
}

// waitConfirmation serializes forms and native controls within their original scope.
func (s *mcpServer) waitConfirmation(ctx context.Context, invocation *toolCall) error {
	for {
		s.confirmMu.Lock()
		var pending <-chan struct{}
		for _, current := range s.calls() {
			if current.confirming != nil && current.scope == invocation.scope {
				pending = current.confirming
				break
			}
		}
		if pending == nil {
			invocation.confirming = make(chan struct{})
			s.confirmMu.Unlock()
			return nil
		}
		s.confirmMu.Unlock()
		select {
		case <-pending:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// releaseConfirmation requires confirmMu to be held.
func (s *mcpServer) releaseConfirmation(invocation *toolCall) {
	close(invocation.confirming)
	invocation.confirming = nil
}

// callIdentity is a tools/call request's tool name and conversation session.
func callIdentity(frame mcpFrame) (name, session string) {
	call := frame.readToolCall()
	return call.Name, call.caller.Session
}

// observationOwner finds the original observation in the same session and scope.
func (s *mcpServer) observationOwner(frame mcpFrame) *toolCall {
	name, session := callIdentity(frame)
	if frame.Method != "tools/call" || name != observationTool {
		return nil
	}
	for _, call := range s.calls() {
		if call.name == observationTool && session == call.session && workflowCallScope(frame) == call.scope {
			return call
		}
	}
	return nil
}

// workflowCallScope identifies the original project/run selection, independently
// of the tool that submits or observes it. The workflow validates the selection.
func workflowCallScope(frame mcpFrame) string {
	if frame.scope != "" {
		return frame.scope
	}
	var params struct {
		Arguments struct {
			Root string
			Run  int
		}
	}
	_ = json.Unmarshal(frame.Params, &params)
	root := params.Arguments.Root
	if root != "" {
		root = filepath.Clean(root)
	}
	return root + "\x00" + strconv.Itoa(params.Arguments.Run)
}

// concurrentWorkflowCall permits original workflow calls beside another wait.
// Configuration and qualified managed workers do not use a control slot.
func concurrentWorkflowCall(frame mcpFrame) bool {
	call := frame.readToolCall()
	switch call.Name {
	case "drive", "workflow_next", "confirm_control", "confirm_conversation", "confirm_native":
		return frame.Method == "tools/call"
	case host.WorkerTool:
		return frame.Method == "tools/call" && (call.operation == "observe" || call.operation == "operations" || call.operation == "hook")
	}
	return false
}

// slotFreeCall identifies calls that do not occupy the ordinary control slot.
func (s *mcpServer) slotFreeCall(frame mcpFrame) bool {
	call := frame.readToolCall()
	// The visible card can return while its originating tool is still active.
	display := call.Name == NativeConfirmationReceiptTool && s.channel != nil && s.channel.NativeConfirmationDisplayVersion(call.caller.Provider) == 2
	return !s.queueOrdinary && frame.Method == "tools/call" && (display || call.Name == "configure" || call.Name == host.WorkerTool && call.operation == "record" || s.managedWorkerCall(frame))
}

// reportProgress sends notifications/progress to a host that asked for it
// until the call ends: the elapsed time and the duty the call waits on.
func (s *mcpServer) reportProgress(ctx context.Context, token json.RawMessage, call *toolCall) {
	started := time.Now()
	ticker := time.NewTicker(s.progressInterval)
	defer ticker.Stop()
	for progress := 1; ; progress++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		message := fmt.Sprintf("%s has been running for %s", call.name, time.Since(started).Round(time.Second))
		if duty := call.duty.Load(); duty != nil && *duty != "" {
			message += "; current duty: " + *duty
		}
		if err := s.encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": token, "progress": progress, "message": message}}); err != nil {
			fmt.Fprintln(s.errout, err)
		}
	}
}

// managedWorkerCall reports a worker call from a native child the host
// manages, which runs beside the controlling call.
func (s *mcpServer) managedWorkerCall(frame mcpFrame) bool {
	if s.queueOrdinary || frame.Method != "tools/call" {
		return false
	}
	call := frame.readToolCall()
	return call.err == nil && call.Name == host.WorkerTool && call.caller.ManagedChild
}

// waitHostReply preserves replies routed before EOF. Explicit cancellation
// rejects execution, returning any received frame for the caller to retain.
func (s *mcpServer) waitHostReply(ctx context.Context, reply <-chan mcpFrame) (frame mcpFrame, received bool, err error) {
	select {
	case frame = <-reply:
		received = true
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
	if !received {
		select {
		case frame = <-reply:
			received = true
		default:
		}
	}
	if err = s.ctx.Err(); err != nil {
		return
	}
	if ctx.Err() != nil && (!received || !errors.Is(context.Cause(ctx), io.EOF)) {
		err = ctx.Err()
	}
	return
}

type nativeControlRejection struct {
	error
	reply json.RawMessage
}

func (nativeControlRejection) Unwrap() error { return ErrHostPermissionRejected }

// ForwardedHostError preserves the original permission decision across the
// JSON-RPC connection to an installed successor.
func ForwardedHostError(err error) any {
	if rejection, ok := err.(nativeControlRejection); ok {
		return rejection.reply
	}
	return map[string]any{"code": -32603, "message": err.Error()}
}

// outboundRequest sends the host a request of the server's own and waits for
// its reply.
func (s *mcpServer) outboundRequest(reqCtx context.Context, method string, params any) (json.RawMessage, error) {
	beforeWrite := func(err error) error {
		if method == "formal-gates/nativeChild" {
			return nativeChildBeforeWrite(params, err)
		}
		return err
	}
	if err := reqCtx.Err(); err != nil {
		return nil, beforeWrite(err)
	}
	prefix := pingIDPrefix
	if method != "ping" {
		prefix = requestIDPrefix
	}
	id := prefix + strconv.FormatInt(s.outboundID.Add(1), 10)
	reply := make(chan mcpFrame, 1)
	invocation, _ := reqCtx.Value(dutyKey{}).(*toolCall)
	control := method == nativeControlMethod && invocation != nil
	if control {
		if err := s.waitConfirmation(reqCtx, invocation); err != nil {
			return nil, err
		}
		defer func() {
			s.confirmMu.Lock()
			s.releaseConfirmation(invocation)
			s.confirmMu.Unlock()
		}()
	}
	pending := outboundCall{method: method, reply: reply}
	if method == nativeControlMethod {
		if control && len(invocation.relatedRequestID) != 0 {
			arguments := maps.Clone(objectOrEmpty(params))
			arguments["_meta"] = map[string]any{relatedRequestKey: nativeControlRelation{Request: invocation.relatedRequestID, Control: id}}
			params = arguments
		}
		pending.control = nestedNativeControl(reqCtx, params)
	}
	if method == NativeCommandMethod {
		arguments := maps.Clone(objectOrEmpty(params))
		arguments["_meta"] = map[string]any{relatedRequestKey: nativeControlRelation{Request: invocation.relatedRequestID, Control: id}}
		params = arguments
	}
	if method == "formal-gates/nativeChild" {
		if operation, ok := params.(workflow.ExecutionOperation); ok && operation.Kind == workflow.ExecutionStart {
			if descriptor, err := host.Lookup(operation.Provider); err == nil && descriptor.Children != nil && descriptor.Children.RequiresRootToolAuthority {
				owner, _ := reqCtx.Value(nativeChildStartCaller{}).(*toolCall)
				if owner == nil {
					owner = invocation
				}
				if owner == nil || len(owner.nativeChildStart) == 0 {
					return nil, fmt.Errorf("HOST_CHILD_PERMISSION_UNAVAILABLE: the original parent call cannot authorize a new child")
				}
				if owner.caller.Provider != operation.Provider || owner.caller.Session != operation.Parent {
					return nil, fmt.Errorf("native child start differs from its original live parent")
				}
				params = struct {
					workflow.ExecutionOperation
					Metadata map[string]json.RawMessage `json:"_meta"`
				}{operation, map[string]json.RawMessage{relatedRequestKey: owner.nativeChildStart}}
			}
		}
	}
	s.confirmMu.Lock()
	if s.transportEOF {
		s.confirmMu.Unlock()
		return nil, beforeWrite(io.EOF)
	}
	s.pendingOutbound[id] = pending
	s.confirmMu.Unlock()
	defer func() {
		s.confirmMu.Lock()
		delete(s.pendingOutbound, id)
		s.confirmMu.Unlock()
	}()
	if err := reqCtx.Err(); err != nil {
		return nil, beforeWrite(err)
	}
	// JSON-RPC params is an object when present; a request without them omits
	// the member, since hosts reject a null params as a malformed frame.
	request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := s.encode(request); err != nil {
		return nil, err
	}
	frame, _, err := s.waitHostReply(reqCtx, reply)
	if err != nil {
		if reqCtx.Err() != nil && method != "ping" {
			_ = s.encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
		}
		return nil, err
	}
	if len(frame.Error) != 0 {
		failure := fmt.Errorf("host %s failed: %s", method, frame.Error)
		var detail struct{ Data struct{ Code string } }
		if method == nativeControlMethod && json.Unmarshal(frame.Error, &detail) == nil && detail.Data.Code == "HOST_PERMISSION_REJECTED" {
			failure = nativeControlRejection{failure, frame.Error}
		}
		return nil, failure
	}
	return frame.Result, nil
}

// confirmNumber reads the sequence suffix of our own form IDs; the boolean
// answers whether the ID was issued this serve run at all.
func confirmNumber(raw json.RawMessage) (int64, bool) {
	var id string
	if json.Unmarshal(raw, &id) != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(id, confirmationIDPrefix), 10, 64)
	return n, err == nil
}

// confirmAnswer classifies one routed elicitation reply.
func (s *mcpServer) confirmAnswer(response mcpFrame, form *Form) error {
	if response.Method == "notifications/cancelled" {
		if form != nil {
			form.Action, form.HostAction = "cancel", "cancel"
		}
		return formActionError("cancel")
	}
	if len(response.Error) != 0 {
		var message string
		if json.Unmarshal(response.Error, &message) != nil {
			message = string(response.Error)
		}
		if form != nil {
			return &FormUnanswered{Reason: message}
		}
		return fmt.Errorf("native confirmation failed: %s", message)
	}
	var result struct {
		Action  string          `json:"action"`
		Content json.RawMessage `json:"content"`
	}
	err := json.Unmarshal(response.Result, &result)
	if err != nil || result.Action != "accept" && result.Action != "decline" && result.Action != "cancel" {
		if form != nil {
			return &FormUnanswered{}
		}
		return fmt.Errorf("native confirmation has no supported host action")
	}
	if form != nil {
		// Codex uses the same empty decline when it cannot present the form and
		// when the client declines. Neither supplies a business decision, and
		// neither does an acceptance without the form's fields.
		var fields map[string]json.RawMessage
		empty := json.Unmarshal(result.Content, &fields) != nil || fields == nil
		if empty && (result.Action == "accept" || s.codexClient && result.Action == "decline") {
			return &FormUnanswered{}
		}
	}
	action := result.Action
	if form != nil {
		form.HostAction = result.Action
		choiceText := s.extendedFormSupported && form.hasChoiceText()
		standard := !choiceText && (form.IsConfirmation() || form.hasChoiceText())
		if choiceText || standard {
			form.RawContent = result.Content
			form.Action = result.Action
			var err error
			if choiceText {
				err = form.decodeQuestions()
			} else {
				err = form.decodeStandard()
			}
			if err != nil && result.Action == "accept" {
				if form.IsConfirmation() {
					form.Action = ""
				}
				return err
			}
			action = form.Action
		} else if result.Action == "accept" {
			form.RawContent, form.Content, form.Action = result.Content, result.Content, result.Action
		} else {
			form.Action = result.Action
		}
		if action != "accept" {
			form.UnacceptedContent = form.Content
			if len(form.UnacceptedContent) == 0 {
				form.UnacceptedContent = result.Content
			}
			form.Content = nil
		}
	}
	if action != "accept" {
		return formActionError(action)
	}
	return nil
}

// retainUnaccepted keeps what the user entered in a form whose answer no
// longer counts.
func (s *mcpServer) retainUnaccepted(response mcpFrame, form *Form) {
	if form == nil {
		return
	}
	original := Form{page: form.page, Questions: form.Questions, RequestedSchema: form.RequestedSchema}
	_ = s.confirmAnswer(response, &original)
	form.RawContent = original.RawContent
	form.Action = original.Action
	form.HostAction = original.HostAction
	form.UnacceptedContent = original.Content
	if len(form.UnacceptedContent) == 0 {
		form.UnacceptedContent = original.UnacceptedContent
	}
}

func (s *mcpServer) confirmOnConnection(ctx context.Context, scope string, value any) error {
	formCtx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(context.Canceled)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer stop()
	owner := &toolCall{cancel: cancel, scope: scope, earlyReplies: map[string]mcpFrame{}}
	s.confirmMu.Lock()
	s.connectionForms[owner] = struct{}{}
	s.confirmMu.Unlock()
	defer func() {
		s.confirmMu.Lock()
		delete(s.connectionForms, owner)
		s.confirmMu.Unlock()
	}()
	return s.confirmation(context.WithValue(formCtx, dutyKey{}, owner))(value)
}

func (s *mcpServer) supportsConfirmation(structured bool) bool {
	return s.formSupported || structured && s.extendedFormSupported
}

// confirmation asks the host to confirm an operation, or to fill a form, for
// the tool call running under callCtx.
func (s *mcpServer) confirmation(callCtx context.Context) func(any) error {
	invocation, _ := callCtx.Value(dutyKey{}).(*toolCall)
	return func(value any) error {
		confirmationCtx := callCtx
		if scoped, ok := value.(contextualConfirmation); ok {
			value = scoped.value
			if scoped.context != nil {
				confirmationCtx = scoped.context
			}
		}
		form, structured := value.(*Form)
		if structured {
			if form == nil {
				return fmt.Errorf("native form is missing its request")
			}
			form.Content = nil
			form.Action = ""
			form.HostAction = ""
			form.UnacceptedContent = nil
			form.RawContent = nil
			form.RequestID = ""
			if form.waitContext != nil {
				confirmationCtx = form.waitContext
			}
		}
		if !s.supportsConfirmation(structured) {
			return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: the current host does not support MCP form elicitation")
		}
		if err := s.waitConfirmation(confirmationCtx, invocation); err != nil {
			return err
		}
		defer func() {
			s.confirmMu.Lock()
			s.releaseConfirmation(invocation)
			s.confirmMu.Unlock()
		}()
		if structured && s.pagedForms && !(s.extendedFormSupported && form.singleQuestion()) {
			return form.askPages(func(page *Form) error { return s.elicit(confirmationCtx, invocation, page) })
		}
		return s.elicit(confirmationCtx, invocation, value)
	}
}

// elicit sends the host one form request and reads its reply. The caller holds
// the confirmation slot of invocation.
func (s *mcpServer) elicit(confirmationCtx context.Context, invocation *toolCall, value any) error {
	form, structured := value.(*Form)
	method := "elicitation/create"
	message := ""
	schema := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	if structured {
		message, schema = form.Message, form.RequestedSchema
		// The extension groups a choice with its text; a form without a
		// choice uses it only when the host lacks the standard form.
		if s.extendedFormSupported && form.hasChoiceText() {
			var err error
			schema, err = form.questionsSchema()
			if err != nil {
				return err
			}
			method = "openai/elicitation/create"
		} else if !s.formSupported {
			method = "openai/elicitation/create"
		} else {
			var err error
			schema, err = form.standardSchema()
			if err != nil {
				return err
			}
			if title, _ := form.RequestedSchema["title"].(string); title != "" {
				message = title + "\n\n" + message
			}
		}
	} else {
		message = confirmationMessage(value.(NativeAnswerCandidate))
	}
	waiter := make(chan mcpFrame, 1)
	sent, resolved := false, false
	s.confirmMu.Lock()
	id := confirmationIDPrefix + strconv.Itoa(int(s.confirmationID.Add(1)))
	defer func() {
		s.confirmMu.Lock()
		delete(s.pendingConfirm, id)
		s.confirmMu.Unlock()
		if sent && !resolved {
			_ = s.encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
		}
	}()
	// Resolve a buffered response before exposing this waiter to EOF.
	if early, ok := invocation.earlyReplies[id]; ok {
		delete(invocation.earlyReplies, id)
		waiter <- early
	} else if invocation.foreignReply {
		s.confirmMu.Unlock()
		return errors.New("native confirmation response belongs to another request")
	} else if s.transportEOF {
		s.confirmMu.Unlock()
		return errors.New("native confirmation was not received: transport closed")
	} else {
		s.pendingConfirm[id] = waiter
	}
	// The host is deciding; anything queued behind this call can never
	// run before it finishes, so queued callers get the busy refusal up
	// front.
	flush := s.queued
	s.queued = nil
	s.confirmMu.Unlock()
	for _, queuedFrame := range flush {
		if err := s.encodeBusy(queuedFrame.ID, busyConfirmation); err != nil {
			fmt.Fprintln(s.errout, err)
		}
	}
	if err := s.encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{
		"mode": "form", "message": message,
		"requestedSchema": schema,
	}}); err != nil {
		return err
	}
	if form != nil {
		form.RequestID = id
	}
	sent = true
	response, received, err := s.waitHostReply(confirmationCtx, waiter)
	resolved = received
	if err != nil {
		if received {
			s.retainUnaccepted(response, form)
		}
		return fmt.Errorf("native confirmation cancelled; operation was not executed")
	}
	return s.confirmAnswer(response, form)
}

func mcpToolResult(value any, callErr error) (map[string]any, error) {
	reply, prepared := value.(MCPToolResult)
	if rejection, ok := value.(semanticContractRejection); ok {
		reply.Program = rejection
	} else if !prepared && callErr == nil {
		body, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		reply.Text = string(body)
	}
	if callErr != nil {
		reply.Text = strings.TrimSpace(reply.Text + "\n\n" + callErr.Error())
	}
	result := map[string]any{"content": []any{map[string]any{"type": "text", "text": reply.Text}}, "isError": callErr != nil}
	if reply.Program != nil {
		body, err := json.Marshal(reply.Program)
		if err != nil {
			return nil, errors.Join(callErr, err)
		}
		result["structuredContent"] = json.RawMessage(body)
	}
	if reply.Metadata != nil {
		result["_meta"] = reply.Metadata
	}
	return result, nil
}

// MCPToolResult is a result whose parts are chosen for their reader: the text
// a conversation reads, the data a program acts on, and client-owned metadata.
// Hosts show the data to the model, so only a result read by a program has any.
type MCPToolResult struct {
	Text     string
	Program  any
	Metadata map[string]any
}

// finishCall sends the prepared original reply and releases its routing slot.
func (s *mcpServer) finishCall(outcome toolCallResult) int {
	writeErr := outcome.recordErr
	if outcome.afterReply != nil {
		defer func() { outcome.afterReply(outcome.err, errors.Join(outcome.responseErr, writeErr)) }()
	}
	if writeErr != nil {
		fmt.Fprintln(s.errout, writeErr)
		return 1
	}
	response := map[string]any{"jsonrpc": "2.0", "id": outcome.id, "result": outcome.result}
	if outcome.responseErr != nil {
		delete(response, "result")
		response["error"] = map[string]any{"code": -32603, "message": outcome.responseErr.Error()}
	}
	if err := s.encode(response); err != nil {
		writeErr = err
		fmt.Fprintln(s.errout, err)
		return 1
	}
	s.confirmMu.Lock()
	finished := s.active
	if waiting, ok := s.independentCalls[string(outcome.id)]; ok {
		finished = waiting
		delete(s.independentCalls, string(outcome.id))
	} else {
		s.active = nil
	}
	if finished != nil && finished.takeover != nil {
		s.queued = append(s.queued, *finished.takeover)
	}
	s.confirmMu.Unlock()
	return -1
}

// initialize records the capabilities the host advertises.
func (s *mcpServer) initialize(raw json.RawMessage) (any, error) {
	var params struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		ClientInfo      struct{ Name string }      `json:"clientInfo"`
	}
	err := json.Unmarshal(raw, &params)
	s.codexClient = params.ClientInfo.Name == "codex-mcp-client"
	s.pagedForms = host.ShowsFormPages(params.ClientInfo.Name)
	if s.channel != nil {
		s.channel.app.Store(false)
		initial := append(json.RawMessage(nil), raw...)
		s.channel.initial.Store(&initial)
		s.channel.childProvider.Store(nil)
		s.channel.wakeProvider.Store(nil)
		s.channel.controlProvider.Store(nil)
		s.channel.commandProvider.Store(nil)
		s.channel.display.Store(nil)
		var experimental map[string]nativeHostCapability
		if json.Unmarshal(params.Capabilities["experimental"], &experimental) == nil {
			capability := experimental["formal-gates/nativeChild"]
			if descriptor, err := host.Lookup(capability.Provider); err == nil && descriptor.Installable && descriptor.ID == capability.Provider && capability.Version == 1 {
				s.channel.childProvider.Store(&capability.Provider)
			}
			wake := experimental[NativeWakeMethod]
			if wake.Version == 1 && s.channel.SupportsNativeChild(wake.Provider) {
				s.channel.wakeProvider.Store(&wake.Provider)
			}
			control := experimental[nativeControlMethod]
			if descriptor, err := host.Lookup(control.Provider); err == nil && descriptor.Installable && descriptor.ID == control.Provider && control.Version == 2 {
				s.channel.controlProvider.Store(&control.Provider)
			}
			command := experimental[NativeCommandMethod]
			if descriptor, err := host.Lookup(command.Provider); err == nil && descriptor.DirectCommandTurn != nil && command.Version == 1 {
				s.channel.commandProvider.Store(&command.Provider)
			}
			display := experimental[NativeConfirmationDisplay]
			if descriptor, err := host.Lookup(display.Provider); err == nil && descriptor.DirectConfirmationPresentation &&
				descriptor.ID == display.Provider && (display.Version == 1 || display.Version == 2) {
				s.channel.display.Store(&display)
			}
		}
	}
	s.formSupported = false
	s.extendedFormSupported = false
	var extensions map[string]json.RawMessage
	capabilities := map[string]any{"tools": map[string]any{}}
	if s.channel != nil {
		// Codex then lends the controller's sandbox state and launcher in each
		// tools/call _meta (openai/codex codex-rs/rmcp-client/src/rmcp_client.rs).
		capabilities["experimental"] = map[string]any{"codex/sandbox-state": map[string]any{}}
	}
	if json.Unmarshal(params.Capabilities["extensions"], &extensions) == nil {
		if s.channel != nil && s.channel.App != nil && s.channel.App.Client == params.ClientInfo.Name {
			var ui struct{ MimeTypes []string }
			if json.Unmarshal(extensions["io.modelcontextprotocol/ui"], &ui) == nil &&
				slices.Contains(ui.MimeTypes, "text/html;profile=mcp-app") {
				s.channel.app.Store(true)
				capabilities["resources"] = map[string]any{}
			}
		}
		var elicitation map[string]json.RawMessage
		if json.Unmarshal(extensions["openai/elicitation"], &elicitation) == nil {
			var capability map[string]json.RawMessage
			s.extendedFormSupported = json.Unmarshal(elicitation["form"], &capability) == nil && capability != nil
		}
	}
	var elicitation map[string]json.RawMessage
	if raw, ok := params.Capabilities["elicitation"]; ok && json.Unmarshal(raw, &elicitation) == nil && elicitation != nil {
		_, s.formSupported = elicitation["form"]
		s.formSupported = s.formSupported || len(elicitation) == 0
	}
	if s.channel != nil {
		s.channel.confirm.Store(nil)
		if s.supportsConfirmation(true) {
			confirm := s.confirmOnConnection
			s.channel.confirm.Store(&confirm)
		}
	}
	return map[string]any{"protocolVersion": params.ProtocolVersion, "capabilities": capabilities, "serverInfo": map[string]any{"name": "formal-gates", "version": "1"}}, err
}

// startCall runs a tool call in the background; its outcome arrives on callDone.
func (s *mcpServer) startCall(frame mcpFrame) error {
	params := frame.readToolCall()
	if params.err != nil {
		return params.err
	}
	callCtx, cancel := context.WithCancelCause(s.ctx)
	s.confirmMu.Lock()
	invocation := &toolCall{id: frame.ID, relatedRequestID: params.relatedRequestID, done: callCtx.Done(), connectionDone: s.ctx.Done(), cancel: cancel, earlyReplies: map[string]mcpFrame{}, scope: workflowCallScope(frame), caller: params.caller}
	if params.nativeChildStart && !params.caller.ManagedChild {
		invocation.nativeChildStart = params.relatedRequestID
		if len(invocation.nativeChildStart) == 0 {
			invocation.nativeChildStart = params.controlRelation.Request
		}
	}
	invocation.name, invocation.session = callIdentity(frame)
	invocation.slotFree = s.slotFreeCall(frame)
	callCtx = context.WithValue(callCtx, dutyKey{}, invocation)
	if frame.scopeResolved {
		callCtx = context.WithValue(callCtx, resolvedWorkflowScopeKey{}, frame.scope)
	}
	independent := invocation.slotFree || !s.queueOrdinary && s.active != nil && concurrentWorkflowCall(frame)
	if independent {
		s.independentCalls[string(frame.ID)] = invocation
	} else {
		s.active = invocation
	}
	s.confirmMu.Unlock()
	confirm := s.confirmation(callCtx)
	if invocation.slotFree && params.Name != NativeConfirmationReceiptTool {
		confirm = func(any) error { return fmt.Errorf("independent tool calls open no form") }
	}
	progressDone := make(chan struct{})
	if len(params.progressToken) != 0 && string(params.progressToken) != "null" {
		go func() {
			defer close(progressDone)
			s.reportProgress(callCtx, params.progressToken, invocation)
		}()
	} else {
		close(progressDone)
	}
	go func() {
		var value any
		err := params.callerErr
		if err == nil {
			value, err = s.call(callCtx, params.Name, params.Arguments, confirm, params.Metadata)
		}
		if errors.Is(context.Cause(callCtx), errObservationTakenOver) {
			value, err = nil, errObservationTakenOver
		}
		cancel(context.Canceled)
		<-progressDone
		result, responseErr := mcpToolResult(value, err)
		outcome := toolCallResult{id: frame.ID, result: result, err: err, responseErr: responseErr, afterReply: invocation.afterReply}
		if s.record != nil {
			outcome.recordErr = s.record(frame.Raw, result)
		}
		s.callDone <- outcome
	}()
	return nil
}

// dispatch answers one request, starting a tool call when free. Callers have
// already handled ping, cancellations, and ID-less notifications.
func (s *mcpServer) dispatch(frame mcpFrame) {
	var result any
	var err error
	errorCode := -32602
	switch frame.Method {
	case "initialize":
		result, err = s.initialize(frame.Params)
	case "tools/list":
		var tools []any
		if s.channel.SupportsMCPApp() {
			tools = s.channel.App.Tools
		} else if s.schemas != nil {
			tools, err = s.schemas()
		}
		result = map[string]any{"tools": tools}
	case "resources/list", "resources/read", "resources/templates/list":
		if !s.channel.SupportsMCPApp() {
			errorCode, err = -32601, fmt.Errorf("unsupported MCP method %s", frame.Method)
			break
		}
		result, err = s.channel.App.resource(frame.Method, frame.Params)
	case "tools/call":
		if err = s.startCall(frame); err == nil {
			return
		}
	default:
		errorCode = -32601
		err = fmt.Errorf("unsupported MCP method %s", frame.Method)
	}
	response := map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result}
	if err != nil {
		delete(response, "result")
		response["error"] = map[string]any{"code": errorCode, "message": err.Error()}
	}
	if err := s.encode(response); err != nil {
		fmt.Fprintln(s.errout, err)
	}
}

func (app *MCPApp) resource(method string, raw json.RawMessage) (any, error) {
	if method == "resources/list" {
		return map[string]any{"resources": []any{}}, nil
	}
	if method == "resources/templates/list" {
		return map[string]any{"resourceTemplates": []any{}}, nil
	}
	var params struct{ URI string }
	if err := json.Unmarshal(raw, &params); err != nil || params.URI != app.URI {
		return nil, fmt.Errorf("unknown MCP App resource")
	}
	return map[string]any{"contents": []any{map[string]any{
		"uri": app.URI, "mimeType": "text/html;profile=mcp-app", "text": app.HTML,
	}}}, nil
}

// closeTransport fails everything waiting on the host and cancels running
// calls so the owner's cleanup runs; it reports whether calls remain.
func (s *mcpServer) closeTransport() bool {
	// A dead transport can never deliver a pending confirmation reply;
	// buffered answers were already routed first.
	s.confirmMu.Lock()
	s.transportEOF = true
	for _, call := range s.calls() {
		call.takeover = nil
	}
	for id, waiter := range s.pendingConfirm {
		delete(s.pendingConfirm, id)
		waiter <- mcpFrame{Error: json.RawMessage(strconv.Quote("native confirmation was not received: transport closed"))}
	}
	for id, call := range s.pendingOutbound {
		delete(s.pendingOutbound, id)
		call.reply <- mcpFrame{Error: json.RawMessage(strconv.Quote("host " + call.method + " was not received: transport closed"))}
	}
	s.confirmMu.Unlock()
	if s.channel != nil && s.channel.Closed != nil {
		s.channel.Closed()
	}
	s.cancelCalls(io.EOF)
	return s.active != nil || len(s.independentCalls) != 0
}

func (s *mcpServer) cancelCalls(cause error) {
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	for _, waiting := range s.independentCalls {
		waiting.cancel(cause)
	}
	for owner := range s.connectionForms {
		owner.cancel(cause)
	}
	if s.active != nil {
		s.active.cancel(cause)
	}
}

// routeResponse delivers a host response to the confirmation or outbound
// request that owns its ID. Our own form IDs can arrive before their waiter
// registers (prebuffered input), so the next exact ID is held until its waiter
// asks. A foreign reply rejects a confirmation only when its owner is unambiguous.
func (s *mcpServer) routeResponse(frame mcpFrame) {
	var id string
	_ = json.Unmarshal(frame.ID, &id)
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	switch {
	case strings.HasPrefix(id, confirmationIDPrefix):
		n, _ := confirmNumber(frame.ID)
		if waiter, ok := s.pendingConfirm[id]; ok {
			delete(s.pendingConfirm, id)
			waiter <- frame
		} else if n == int64(s.confirmationID.Load())+1 {
			for _, call := range s.calls() {
				call.earlyReplies[id] = frame
			}
		}
	case strings.HasPrefix(id, pingIDPrefix) || strings.HasPrefix(id, requestIDPrefix):
		// A stale reply to our own request is still ours, never foreign.
		if call, waiting := s.pendingOutbound[id]; waiting {
			delete(s.pendingOutbound, id)
			call.reply <- frame
		}
	default:
		calls := s.calls()
		if len(calls) != 1 {
			return
		}
		if len(s.pendingConfirm) == 1 {
			for waitingID, waiter := range s.pendingConfirm {
				delete(s.pendingConfirm, waitingID)
				waiter <- mcpFrame{Error: json.RawMessage(strconv.Quote("native confirmation response belongs to another request"))}
			}
		} else if len(s.pendingConfirm) == 0 {
			calls[0].foreignReply = true
		}
	}
}

// calls returns the existing foreground and independent call owners.
func (s *mcpServer) calls() []*toolCall {
	calls := make([]*toolCall, 0, len(s.independentCalls)+1)
	if s.active != nil {
		calls = append(calls, s.active)
	}
	for _, call := range s.independentCalls {
		calls = append(calls, call)
	}
	for owner := range s.connectionForms {
		calls = append(calls, owner)
	}
	return calls
}

// cancelRequest cancels the call or form a notifications/cancelled names.
func (s *mcpServer) cancelRequest(frame mcpFrame) {
	delete(s.scopePending, string(frame.RequestID))
	// A cancelled takeover never starts; the host already stopped waiting.
	s.confirmMu.Lock()
	calls := s.calls()
	s.confirmMu.Unlock()
	for _, call := range calls {
		if call.takeover != nil && bytes.Equal(frame.RequestID, call.takeover.ID) {
			call.takeover = nil
			return
		}
	}
	if waiting := s.independentCalls[string(frame.RequestID)]; waiting != nil {
		waiting.cancel(context.Canceled)
	}
	callCancelled := s.active != nil && bytes.Equal(frame.RequestID, s.active.id)
	if callCancelled {
		s.active.cancel(context.Canceled)
	}
	var cancelled string
	formID := json.Unmarshal(frame.RequestID, &cancelled) == nil
	s.confirmMu.Lock()
	for id, waiter := range s.pendingConfirm {
		if formID && cancelled == id {
			delete(s.pendingConfirm, id)
			waiter <- frame
		}
	}
	s.confirmMu.Unlock()
}

// takeNativeControlTool admits the one nested tool prepared for an awaiting
// reverse request while the original foreground call still owns it.
func (s *mcpServer) takeNativeControlTool(call *mcpToolCall) bool {
	relation := call.controlRelation
	requestID, err := decodeNativeJSON(relation.Request)
	if err != nil {
		return false
	}
	arguments, err := decodeNativeJSON(call.Arguments)
	if err != nil {
		return false
	}
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	var live bool
	for _, original := range s.calls() {
		if bytes.Equal(original.relatedRequestID, relation.Request) {
			select {
			case <-original.done:
			default:
				live = true
			}
		}
	}
	if !live {
		return false
	}
	for id, awaiting := range s.pendingOutbound {
		expected := awaiting.control
		if expected == nil || expected.controlID != relation.Control || expected.name != call.Name ||
			!proofcodec.ValuesEqual(expected.requestID, requestID) || !proofcodec.ValuesEqual(expected.arguments, arguments) {
			continue
		}
		select {
		case <-expected.done:
			return false
		default:
		}
		awaiting.control = nil
		s.pendingOutbound[id] = awaiting
		return true
	}
	return false
}

// receive handles one frame from the host; it reports a non-negative exit
// code when serving has to stop.
func (s *mcpServer) receive(frame mcpFrame) int {
	if frame.Method == "" && len(frame.ID) != 0 {
		s.routeResponse(frame)
		return -1
	}
	if frame.Method == "notifications/cancelled" {
		s.cancelRequest(frame)
		return -1
	}
	if len(frame.ID) == 0 {
		return -1
	}
	if frame.Method == "ping" {
		if err := s.encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{}}); err != nil {
			fmt.Fprintln(s.errout, err)
			return 1
		}
		return -1
	}
	if !frame.scopeResolved && (concurrentWorkflowCall(frame) || s.managedWorkerCall(frame)) && s.channel != nil && s.channel.WorkflowScope != nil {
		s.scopePending[string(frame.ID)] = true
		s.scopeQueue = append(s.scopeQueue, frame)
		return -1
	}

	if frame.Method == "tools/call" {
		call := frame.readToolCall()
		if call.controlRelation.Control != "" {
			if s.takeNativeControlTool(call) {
				s.dispatch(frame)
			} else if err := s.encodeBusy(frame.ID, errNativeControlRequestUnavailable.Error()); err != nil {
				fmt.Fprintln(s.errout, err)
				return 1
			}
			return -1
		}
	}
	if s.slotFreeCall(frame) {
		s.dispatch(frame)
		return -1
	}
	waiting := s.active
	if waiting == nil {
		for _, call := range s.independentCalls {
			// Independent calls also include concurrent workflow waits.
			if !call.slotFree && (waiting == nil || bytes.Compare(call.id, waiting.id) < 0) {
				waiting = call
			}
		}
	}
	if waiting != nil {
		s.confirmMu.Lock()
		confirming := s.nativeConfirmationPending()
		sameScopeConfirmation := false
		for _, current := range s.calls() {
			sameScopeConfirmation = sameScopeConfirmation || current.confirming != nil && workflowCallScope(frame) == current.scope
		}
		blockedConfirmation := sameScopeConfirmation || waiting.confirming != nil
		if s.queueOrdinary && !confirming {
			s.queued = append(s.queued, frame)
			s.confirmMu.Unlock()
			return -1
		}
		s.confirmMu.Unlock()
		// A host that gave up waiting may observe again: the newer call
		// replaces the older wait once that has returned. A pending native
		// confirmation is never taken over.
		if owner := s.observationOwner(frame); owner != nil && !sameScopeConfirmation {
			if owner.takeover != nil {
				if err := s.encodeBusy(owner.takeover.ID, errObservationTakenOver.Error()); err != nil {
					fmt.Fprintln(s.errout, err)
					return 1
				}
			}
			owner.takeover = &frame
			owner.cancel(errObservationTakenOver)
			return -1
		}
		if !s.queueOrdinary && concurrentWorkflowCall(frame) && !sameScopeConfirmation {
			s.dispatch(frame)
			return -1
		}
		if err := s.encodeBusy(frame.ID, s.busyMessage(waiting, blockedConfirmation)); err != nil {
			fmt.Fprintln(s.errout, err)
			return 1
		}
		return -1
	}
	s.dispatch(frame)
	return -1
}

// dispatchQueued starts the observation that took over the finished call, or
// the requests queued behind it, until one of them becomes the active call.
func (s *mcpServer) dispatchQueued() {
	for {
		s.confirmMu.Lock()
		if len(s.queued) == 0 {
			s.confirmMu.Unlock()
			return
		}
		next := s.queued[0]
		s.queued = s.queued[1:]
		s.confirmMu.Unlock()
		s.dispatch(next)
		if s.active != nil {
			return
		}
	}
}

// exit ends serving after the transport closed and every call finished.
func (s *mcpServer) exit() int {
	select {
	case err := <-s.decodeDone:
		fmt.Fprintln(s.errout, err)
		return 1
	default:
		return 0
	}
}

func (s *mcpServer) serve() int {
	frames, eof := s.frames, false
	for {
		var requests chan mcpFrame
		var next mcpFrame
		if len(s.scopeQueue) > 0 {
			requests, next = s.scopeRequests, s.scopeQueue[0]
		}
		select {
		case requests <- next:
			s.scopeQueue = s.scopeQueue[1:]
		case frame := <-s.scoped:
			if !s.scopePending[string(frame.ID)] {
				continue
			}
			delete(s.scopePending, string(frame.ID))
			if code := s.receive(frame); code >= 0 {
				return code
			}
			if eof {
				s.cancelCalls(io.EOF)
				if s.active == nil && len(s.independentCalls) == 0 && len(s.scopePending) == 0 {
					return s.exit()
				}
			}

		case frame, ok := <-frames:
			if !ok {
				frames, eof = nil, true
				if s.closeTransport() || len(s.scopePending) != 0 {
					continue
				}
				return s.exit()
			}
			if code := s.receive(frame); code >= 0 {
				return code
			}
		case outcome := <-s.callDone:
			if code := s.finishCall(outcome); code >= 0 {
				return code
			}
			s.dispatchQueued()
			if eof && s.active == nil && len(s.independentCalls) == 0 && len(s.scopePending) == 0 {
				return s.exit()
			}
		case <-s.ctx.Done():
			s.cancelCalls(context.Canceled)
			for s.active != nil || len(s.independentCalls) != 0 {
				if code := s.finishCall(<-s.callDone); code >= 0 {
					return code
				}
			}
			return 0
		}
	}
}

// The accepted payload must occur in a successful original native tool call.
func verifySemanticCall(directory string, body []byte, turnID string, services ExecutionServices) error {
	var implementation nativeImplementation
	if turnID != "" {
		request, _, err := services.nativeRequest(directory)
		if err != nil {
			return err
		}
		implementation, _ = nativeImplementationFor(textOf(getOf(request, "provider")))
	}
	file, err := os.Open(filepath.Join(directory, worker.ToolCallsFile))
	if err != nil {
		return err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	for scan.Scan() {
		value, err := decodeUniqueKeys(scan.Bytes())
		if err != nil {
			return err
		}
		request := getOf(value, "request")
		arguments, session, submitted := nativeSemanticCall(request, getOf(value, "result"))
		if !submitted {
			continue
		}
		canonical, err := json.Marshal(arguments)
		if err != nil {
			return err
		}
		if !bytes.Equal(canonical, body) {
			continue
		}
		params := getOf(request, "params")
		if turnID != "" {
			var originalTurn string
			if implementation.toolTurn != nil {
				metadata, err := json.Marshal(getOf(params, "_meta"))
				if err != nil {
					return err
				}
				originalTurn, err = implementation.toolTurn(context.Background(), directory, nativeSemanticTool, metadata, turnID)
				if err != nil {
					return err
				}
			} else {
				originalTurn, _ = getOf(params, "turnId").(string)
			}
			if originalTurn != turnID {
				continue
			}
		}
		if session != "" {
			ref, _, err := hostWorkerInvocation(directory, services)
			if err != nil {
				return err
			}
			if session != ref.Session {
				return fmt.Errorf("semantic worker caller differs from original child")
			}
		}
		return verifyNativeInput(directory)
	}
	if err := scan.Err(); err != nil {
		return err
	}
	return fmt.Errorf("semantic payload has no successful original native tool call")
}
