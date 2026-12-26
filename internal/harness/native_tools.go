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
	"strings"
	"syscall"
	"unicode/utf8"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/mcp"
	"formal-gates/internal/settings"
)

const nativeWorkspaceTool = "workspace"
const nativeSemanticTool = "submit_semantics"
const nativeCommandTool = "run_command"
const nativeToolContextFile = "native-tool-context.json"

var nativeToolRecords = []string{worker.ToolCallsFile, nativeToolContextFile}

// signedGrant decodes the runner request's signed execution grant
// (binding.execution_grant); its Method is empty when none was signed. A
// field of the wrong type leaves the others decoded, so the method still
// decides which tools the runner holds.
func signedGrant(request any) host.ExecutionGrant {
	var grant host.ExecutionGrant
	_ = decodeValue(jsondoc.Get(jsondoc.Get(request, "binding"), host.ExecutionGrantField), &grant)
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
	if jsondoc.Get(request, "engine") == nil {
		return jsondoc.Get(request, "read_only") == false
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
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
	if resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace"))) != c.Workspace {
		return fmt.Errorf("published tool target differs from original workspace")
	}
	if c.Action != "" && jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "actionId")) != c.Action {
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
	if jsondoc.Get(request, "engine") == nil {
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
	body, err := atomicfile.ReadFile(jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path")))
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
	if err != nil || jsondoc.Get(request, "engine") == nil {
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
	workspace := jsondoc.Text(jsondoc.Get(request, "workspace"))
	readOnly, ok := jsondoc.Get(request, "read_only").(bool)
	if !ok || !filepath.IsAbs(workspace) {
		return nil, fmt.Errorf("native tools require the original workspace and read-only policy")
	}
	t := &nativeWorkspaceTools{provider: jsondoc.Text(jsondoc.Get(request, "provider")), directory: directory, workspace: resolveNativePath(workspace), readOnly: readOnly, requestDigest: digest, evidence: filepath.Join(directory, "tool-facts.jsonl")}
	grant := signedGrant(request)
	t.controllerCommands = grant.ControllerCommands()
	t.controllerEditChecks = grant.Handoff != nil && grant.Handoff.EditChecks
	t.confinement = grant.Confinement
	t.runtimeFiles = lifecycle.VCSRuntimeFiles(vcs.RuntimeFiles{})
	if jsondoc.Get(request, "engine") != nil {
		execution, err := json.Marshal(jsondoc.Get(jsondoc.Get(request, "engine"), "execution"))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(execution, &t.execution); err != nil {
			return nil, err
		}
		t.action = jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "actionId"))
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
	access, err := admitWorkspace(t.directory, jsondoc.Object(request), t.services)
	if err != nil {
		return err
	}
	t.access = access
	if jsondoc.Get(request, "engine") != nil {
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
					result["slices"] = append(jsondoc.List(result["slices"]), slicesByID[file.slice])
				}
				owner = slicesByID[file.slice]
			}
			owner[file.group] = append(jsondoc.List(owner[file.group]), change)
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

func rejectSemanticContract(err error) (any, error) {
	return mcp.SemanticContractRejection{RequirementRejected: true}, err
}

func (t *nativeWorkspaceTools) submitSemantics(raw json.RawMessage, turnID string) (any, error) {
	value, err := jsondoc.DecodeUnique(raw)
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
		if jsondoc.Get(value, "blockingFact") == workflow.BlockingHostPermissionDenied && t.hostWorker && !worker.NativeCommands(input.Handler) {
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
	issued, err := jsondoc.Decode(request)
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
	return mcp.ServeTools(signalled, in, out, errout, declare, func(ctx context.Context, name string, arguments json.RawMessage, _ func(any) error, metadata json.RawMessage) (any, error) {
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

// The accepted payload must occur in a successful original native tool call.
func verifySemanticCall(directory string, body []byte, turnID string, services ExecutionServices) error {
	var implementation nativeImplementation
	if turnID != "" {
		request, _, err := services.nativeRequest(directory)
		if err != nil {
			return err
		}
		implementation, _ = nativeImplementationFor(jsondoc.Text(jsondoc.Get(request, "provider")))
	}
	file, err := os.Open(filepath.Join(directory, worker.ToolCallsFile))
	if err != nil {
		return err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	for scan.Scan() {
		value, err := jsondoc.DecodeUnique(scan.Bytes())
		if err != nil {
			return err
		}
		request := jsondoc.Get(value, "request")
		arguments, session, submitted := nativeSemanticCall(request, jsondoc.Get(value, "result"))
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
		params := jsondoc.Get(request, "params")
		if turnID != "" {
			var originalTurn string
			if implementation.toolTurn != nil {
				metadata, err := json.Marshal(jsondoc.Get(params, "_meta"))
				if err != nil {
					return err
				}
				originalTurn, err = implementation.toolTurn(context.Background(), directory, nativeSemanticTool, metadata, turnID)
				if err != nil {
					return err
				}
			} else {
				originalTurn, _ = jsondoc.Get(params, "turnId").(string)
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
