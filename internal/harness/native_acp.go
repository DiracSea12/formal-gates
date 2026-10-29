package harness

// The shared ACP session layer. Every ACP host adapter runs the same
// sequence over the plain transport: read the dispatch's common inputs,
// spawn the host child, initialize gated by the platform's capability check,
// session/new (or the platform's resume method for a carried identity),
// bind the negotiated configOptions
// selection through set_config_option readback, then run one unbounded
// session/prompt turn gated on the host's end_turn.
// An adapter supplies only its real deltas as spec fields: the launch argv,
// the transport hooks, the resume method, the error-family prefix, whether it
// drives session/close, the create's additional-server list, the capability
// gate. Everything else is this file.

import (
	"fmt"
	"formal-gates/internal/host"
	"path/filepath"
	"time"
)

// acpPermissionInteraction owns the shared ACP request-permission contract.
// The frame shapes follow @agentclientprotocol/sdk's permission schemas:
//
//   - Request params: @agentclientprotocol/sdk 1.4.0 (the SDK the dsh acp app
//     imports) schema/zod.gen.js zRequestPermissionRequest -
//     {sessionId, toolCall: {toolCallId, ...}, options: [{optionId, name,
//     kind: allow_once|allow_always|reject_once|reject_always}]}. The dsh acp
//     app builds exactly this on its approval/request hook
//     (@deepseek-ai/dsh-acp lib/index.js, "approval/request" handler) with
//     option ids "allow-once" and "reject-once".
//   - Request identity: ACP has no id inside the params; the JSON-RPC frame id
//     is it (sdk dist/jsonrpc.js prepareRequest: {jsonrpc: "2.0", id:
//     nextRequestId++, method, params}; one connection assigns each id once
//     and ACP never re-announces).
//   - Reply shape: zRequestPermissionResponse - {outcome: {outcome:
//     "selected", optionId}} or {outcome: {outcome: "cancelled"}}. The dsh
//     acp app reads exactly `outcome.outcome === "cancelled"` and
//     `outcome.optionId === "allow-once"` off the reply.
var acpPermissionInteraction = nativeInteractionSpec{
	method: "session/request_permission",
	requestID: func(params map[string]any, frameID any) (string, error) {
		if frameID == nil {
			return "", &bindingError{message: "ACP_INTERACTION: permission request carries no frame id"}
		}
		return nativeSerializeID(frameID), nil
	},
	summary: func(params map[string]any) string {
		toolCall := objectOrEmpty(getOf(params, "toolCall"))
		if id := textOf(getOf(toolCall, "toolCallId")); id != "" && id != "null" {
			return "permission for tool call " + id
		}
		return "permission request"
	},
	options: func(params map[string]any) any { return getOf(params, "options") },
	body: func(params map[string]any) map[string]any {
		// The toolCall names the operation being approved (its toolCallId and
		// whatever else the host put in it) and persists verbatim.
		return nativePickParams(params, "toolCall")
	},
	reply: func(params map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel {
			return map[string]any{"result": map[string]any{
				"outcome": map[string]any{"outcome": "cancelled"}}}, nil
		}
		for _, option := range listOf(getOf(params, "options")) {
			if valuesEqual(getOf(option, "optionId"), choice.OptionID) {
				return map[string]any{"result": map[string]any{"outcome": map[string]any{
					"outcome": "selected", "optionId": choice.OptionID}}}, nil
			}
		}
		return nil, &blockedError{message: "ACP_INTERACTION: option is not one the host offered: " + choice.OptionID}
	},
}

// acpObservesDelivered is ACP's attribution rule for a delivered hold's
// continuation (hooks.observes). Two kinds of fact may confirm it:
//
//   - A session/update of the held session whose tool-card update names the
//     held request's toolCallId. The host's own protocol stack (dsh-acp
//     lib/index.js toolCallUpdate/toolResultUpdate) puts toolCallId at the
//     update's top level with sessionUpdate "tool_call" or "tool_call_update"
//     and content an array; metadata updates - available_commands_update, mode
//     or title traffic - name no tool call and never confirm.
//   - A plain response frame. While a hold is delivered this adapter's request
//     loop has exactly one request in flight - that session's prompt, because
//     request sends one frame and blocks on its matching reply - so a response
//     arriving then is the original operation answering.
func acpObservesDelivered(hold *nativePendingHold, message map[string]any) bool {
	if !isLiveMethod(getOf(message, "method")) {
		return true
	}
	if !valuesEqual(message["method"], "session/update") {
		return false
	}
	params := objectOrEmpty(getOf(message, "params"))
	if !valuesEqual(getOf(params, "sessionId"), getOf(hold.params, "sessionId")) {
		return false
	}
	toolCallID, _ := getOf(objectOrEmpty(getOf(hold.params, "toolCall")), "toolCallId").(string)
	update := objectOrEmpty(getOf(params, "update"))
	kind := getOf(update, "sessionUpdate")
	if !valuesEqual(kind, "tool_call") && !valuesEqual(kind, "tool_call_update") {
		return false
	}
	return toolCallID != "" && valuesEqual(getOf(update, "toolCallId"), toolCallID)
}

// acpEnvelope is the JSON-RPC 2.0 frame shape every ACP host speaks.
func acpEnvelope(value map[string]any) map[string]any {
	framed := map[string]any{"jsonrpc": "2.0"}
	for key, item := range value {
		framed[key] = item
	}
	return framed
}

// acpSelection maps an ACP configOptions list to {id: currentValue}, a missing
// currentValue becoming null.
func acpSelection(raw any) (map[string]any, error) {
	out := map[string]any{}
	for _, option := range listOf(getOf(raw, "configOptions")) {
		id, err := mustEntry(option, "id")
		if err != nil {
			return nil, err
		}
		out[textOf(id)] = getOf(option, "currentValue")
	}
	return out, nil
}

// acpConfiguredIs reports whether the selection currently holds the requested
// value for one option; selection values are strings or null.
func acpConfiguredIs(configured map[string]any, option, requested string) bool {
	current, _ := configured[option].(string)
	return current == requested
}

// acpVerifyStart is verify_start for ACP adapters: the persisted session
// acknowledgement must name the recorded identity.
func acpVerifyStart(_ any, acknowledgement any, identity string) error {
	if getOf(acknowledgement, "sessionId") != identity {
		return fmt.Errorf("native session acknowledgement differs")
	}
	return nil
}

// readACPRecoveryInputs reads both original artifacts before checking their
// workspace binding and retains their original field values.
func readACPRecoveryInputs(directory, prefix string) (any, any, error) {
	identity, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return nil, nil, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, nil, err
	}
	workspace, err := mustEntry(identity, "workspace")
	if err != nil {
		return nil, nil, err
	}
	requestWorkspace, err := mustEntry(request, "workspace")
	if err != nil {
		return nil, nil, err
	}
	if !valuesEqual(workspace, requestWorkspace) {
		return nil, nil, &blockedError{message: prefix + "_RECONCILE: workspace changed"}
	}
	return identity, request, nil
}

// acpDispatch is the shared front of an ACP execute request: the platform
// dispatch plus the carried identity an ACP adapter resumes.
type acpDispatch struct {
	*nativeDispatch
	identity string
}

// newACPDispatch reads the execute request's shared inputs through the common
// dispatch and adds the request's carried identity.
func newACPDispatch(request any, directory string, capture func() (map[string]any, error)) (*acpDispatch, error) {
	dispatch, err := newNativeDispatch(request, directory, capture)
	if err != nil {
		return nil, err
	}
	return &acpDispatch{nativeDispatch: dispatch, identity: textOf(getOrOf(request, "identity", ""))}, nil
}

// acpSessionSpec is one ACP platform's session contract: how the host child
// launches (argv plus the transport's hooks), which method continues a
// carried identity, the error-family prefix on the run's refusals, the
// create's additional-server list (nil is the empty list), whether the
// adapter drives session/close, the capability gate over the host's
// initialize answer.
type acpSessionSpec struct {
	prefix       string
	argv         []string
	hooks        nativeHooks
	resume       string
	servers      []any
	sessionClose bool
	capable      func(initialize any) error
}

// acpSession is one live ACP host session: the client transport, the observed
// identity, the host's own handshake and create answers, and the negotiated
// selection.
type acpSession struct {
	client     *nativeClient
	spec       acpSessionSpec
	dispatch   *acpDispatch
	attached   bool
	identity   string
	initialize any
	created    map[string]any
	configured map[string]any
}

// connect spawns the host child under the platform's transport contract. The
// session is not protocol-started: defer close and call open.
func (d *acpDispatch) connect(spec acpSessionSpec) (*acpSession, error) {
	client, err := newNativeClientWithEnv(spec.hooks, spec.argv, d.workspace, d.directory, d.environment)
	if err != nil {
		return nil, err
	}
	return &acpSession{client: client, spec: spec, dispatch: d}, nil
}

// open runs the shared protocol front: the initialize handshake gated by the
// platform's capability check, then session/new — or the platform's resume
// method when the dispatch carries an identity — and the observed-identity
// binding: the host's answer
// must name the session it opened or the exact identity it was asked to
// continue.
func (s *acpSession) open() error {
	initialize, err := s.client.request("initialize",
		map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		return err
	}
	s.initialize = initialize
	if err := s.spec.capable(initialize); err != nil {
		return err
	}
	servers := s.spec.servers
	if servers == nil {
		servers = []any{}
	}
	// ACP's create params carry the additional-server list even when the
	// platform mounts its tools elsewhere: an absent list is not an empty one.
	params := map[string]any{"cwd": s.dispatch.workspace, "mcpServers": servers}
	method := "session/new"
	if s.dispatch.identity != "" {
		params["sessionId"] = s.dispatch.identity
		method = s.spec.resume
	}
	created, err := s.client.request(method, params)
	if err != nil {
		return err
	}
	observed, _ := getOrOf(created, "sessionId", any(s.dispatch.identity)).(string)
	if observed == "" || (s.dispatch.identity != "" && observed != s.dispatch.identity) {
		return &blockedError{message: s.spec.prefix + "_BINDING: missing or changed identity"}
	}
	s.identity = observed
	s.attached = true
	// The acknowledgement is the host's own create answer; the observed
	// identity stays bound to it even when the answer names none.
	s.created = objectOrEmpty(created)
	s.created["sessionId"] = observed
	s.configured, err = acpSelection(s.created)
	if err != nil {
		return err
	}
	return s.persistIdentity()
}

func (s *acpSession) persistIdentity() error {
	return writeAtomicJSON(filepath.Join(s.dispatch.directory, "identity.json"), map[string]any{
		"identity": s.identity, "workspace": s.dispatch.workspace,
		"selection": s.configured, "acknowledgement": s.created})
}

// configure applies requested options through native readback. Each accepted
// choice updates the original identity record; interrupted negotiation keeps
// the last acknowledged choice and the original create/resume acknowledgement.
func (s *acpSession) configure() error {
	configured := s.configured
	for _, name := range []string{"model", "reasoning_effort"} {
		requested, _ := getOrOf(s.dispatch.request, name, "").(string)
		if requested == "" || acpConfiguredIs(configured, name, requested) {
			continue
		}
		changed, err := s.client.request("session/set_config_option",
			map[string]any{"sessionId": s.identity, "configId": name, "value": requested})
		if err != nil {
			return err
		}
		updated, err := acpSelection(changed)
		if err != nil {
			return err
		}
		if !acpConfiguredIs(updated, name, requested) {
			return &blockedError{message: s.spec.prefix + "_CONFIG: " + name + " selection was not applied"}
		}
		for key, value := range updated {
			configured[key] = value
		}
		if err := s.persistIdentity(); err != nil {
			return err
		}
	}
	return nil
}

// turn issues the prompt text as one unbounded session/prompt turn and
// settles the invocation's queued messages; the raw prompt result is the
// caller's to gate through endTurn.
func (s *acpSession) turn(services []ExecutionServices) (any, error) {
	promptValue, err := mustEntry(s.dispatch.request, "prompt")
	if err != nil {
		return nil, err
	}
	promptText, isString := promptValue.(string)
	if !isString {
		return nil, fmt.Errorf("prompt must be a string")
	}
	response, err := s.client.request("session/prompt",
		map[string]any{"sessionId": s.identity,
			"prompt": []any{map[string]any{"type": "text", "text": promptText}}},
		nativeUnbounded)
	if err != nil {
		return nil, err
	}
	if err := settleQueuedMessages(s.dispatch.directory, s.dispatch.request, nil, services); err != nil {
		return nil, err
	}
	return response, nil
}

// endTurn is the host's turn-end verdict: anything but its own end_turn stop
// reason is the run's refusal.
func (s *acpSession) endTurn(response any) error {
	if !valuesEqual(getOf(response, "stopReason"), "end_turn") {
		return &blockedError{message: s.spec.prefix + "_STOP: " + textOf(getOf(response, "stopReason"))}
	}
	return nil
}

// detach asks the host to close the session now; a platform whose host owns
// session/close calls it where its semantics say the session ends.
func (s *acpSession) detach(timeout ...time.Duration) error {
	if _, err := s.client.request(s.client.hooks.closeMethodOr(),
		map[string]any{"sessionId": s.identity}, timeout...); err != nil {
		return err
	}
	s.attached = false
	return nil
}

// close is the deferred teardown: a platform that drives session/close
// releases a still-open session first (its failure never hides a result); the
// transport always closes.
func (s *acpSession) close() {
	if s.spec.sessionClose && s.attached {
		closeNativeSession(s.client, s.identity)
	}
	s.attached = false
	_ = s.client.close()
}

func acpSelectionCatalogue(raw any) host.SelectionCatalogue {
	catalogue := host.SelectionCatalogue{Source: "ACP configOptions"}
	for _, option := range listOf(getOf(raw, "configOptions")) {
		switch getOf(option, "id") {
		case "model":
			catalogue.Current.Model = nativeSelectionString(getOf(option, "currentValue"))
			var collect func(any)
			collect = func(options any) {
				for _, entry := range listOf(options) {
					if nested, ok := entryOf(entry, "options"); ok {
						collect(nested)
					} else if value := nativeSelectionString(getOf(entry, "value")); value != "" {
						catalogue.Models = append(catalogue.Models, host.ModelOption{Value: value, Label: nativeSelectionString(getOf(entry, "name"))})
					}
				}
			}
			collect(getOf(option, "options"))
		case "reasoning_effort":
			catalogue.Current.Effort = nativeSelectionString(getOf(option, "currentValue"))
		}
	}
	catalogue.Default = catalogue.Current
	for i := range catalogue.Models {
		if catalogue.Models[i].Value != catalogue.Current.Model {
			continue
		}
		catalogue.Models[i].Efforts = []string{}
		catalogue.Models[i].DefaultEffort = catalogue.Current.Effort
		for _, option := range listOf(getOf(raw, "configOptions")) {
			if getOf(option, "id") == "reasoning_effort" {
				catalogue.Models[i].Efforts = nativeStringValues(getOf(option, "options"), "value")
			}
		}
	}
	return catalogue
}

// acpHooks binds ACP framing, permission attribution and per-message waits
// to the native transport.
func acpHooks(prefix string, startupTimeout time.Duration) nativeHooks {
	return nativeHooks{
		transportPrefix: prefix + "_TRANSPORT",
		requestPrefix:   prefix + "_NATIVE",
		defaultTimeout:  startupTimeout,
		bounded:         false,
		closedKey:       "transport_error",
		closedMessage:   "native ACP process closed its output",
		invalidMessage:  "non-JSON ACP output",
		interactions:    []nativeInteractionSpec{acpPermissionInteraction},
		observes:        acpObservesDelivered,
		identify:        func(c *nativeClient) any { return c.nextCounter() },
		envelope:        acpEnvelope,
	}
}
