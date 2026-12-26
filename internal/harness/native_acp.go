package harness

// The shared ACP session layer. Every ACP host adapter runs the same
// sequence over the plain transport: read the dispatch's common inputs,
// spawn the host child, initialize gated by the platform's capability check,
// open the session, bind the negotiated configOptions
// selection through set_config_option readback, then run one unbounded
// session/prompt turn gated on the host's end_turn.
// An adapter supplies its launch arguments, transport hooks, error prefix,
// additional servers and any platform-specific capability requirements.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var acpInteractions = nativeInteractionSpecs{acpPermissionInteraction}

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
	project: func(record map[string]any) nativeInteractionProjection {
		projection := nativeInteractionProjection{
			permission: true,
			operation:  nativePickParams(jsondoc.Object(record["toolCall"]), "toolCallId", "name", "title", "kind", "rawInput"),
		}
		for i, option := range jsondoc.List(record["options"]) {
			switch kind := jsondoc.Get(option, "kind"); {
			case kind == "allow_once" && projection.allowOnce == 0:
				projection.allowOnce = i + 1
			case kind == "reject_once" && projection.rejectOnce == 0:
				projection.rejectOnce = i + 1
			}
		}
		return projection
	},
	requestID: func(params map[string]any, frameID any) (string, error) {
		if frameID == nil {
			return "", &bindingError{message: "ACP_INTERACTION: permission request carries no frame id"}
		}
		return nativeSerializeID(frameID), nil
	},
	summary: func(params map[string]any) string {
		toolCall := jsondoc.Object(jsondoc.Get(params, "toolCall"))
		if id := jsondoc.Text(jsondoc.Get(toolCall, "toolCallId")); id != "" && id != "null" {
			return "permission for tool call " + id
		}
		return "permission request"
	},
	options: func(params map[string]any) any { return jsondoc.Get(params, "options") },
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
		for _, option := range jsondoc.List(jsondoc.Get(params, "options")) {
			if jsondoc.ValuesEqual(jsondoc.Get(option, "optionId"), choice.OptionID) {
				return map[string]any{"result": map[string]any{"outcome": map[string]any{
					"outcome": "selected", "optionId": choice.OptionID}}}, nil
			}
		}
		return nil, &blockedError{message: "ACP_INTERACTION: option is not one the host offered: " + choice.OptionID}
	},
}

// acpEnvelope is the JSON-RPC 2.0 frame shape every ACP host speaks.
func acpEnvelope(value map[string]any) map[string]any {
	framed := map[string]any{"jsonrpc": "2.0"}
	for key, item := range value {
		framed[key] = item
	}
	return framed
}

func acpSessionCapabilities(initialize any) map[string]any {
	return jsondoc.Object(jsondoc.Get(jsondoc.Get(initialize, "agentCapabilities"), "sessionCapabilities"))
}

func acpSupportsSessionClose(initialize any) bool {
	_, supported := acpSessionCapabilities(initialize)["close"].(map[string]any)
	return supported
}

const acpResumeMethod = "session/resume"

func acpResumeParams(session, workspace string, servers []any) map[string]any {
	return map[string]any{"sessionId": session, "cwd": workspace, "mcpServers": servers}
}

// acpSelection maps an ACP configOptions list to {id: currentValue}, a missing
// currentValue becoming null.
func acpSelection(raw any) (map[string]any, error) {
	out := map[string]any{}
	for _, option := range jsondoc.List(jsondoc.Get(raw, "configOptions")) {
		id, err := mustEntry(option, "id")
		if err != nil {
			return nil, err
		}
		out[jsondoc.Text(id)] = jsondoc.Get(option, "currentValue")
	}
	return out, nil
}

// acpVerifyStart is verify_start for ACP adapters: the persisted session
// acknowledgement must name the recorded identity.
func acpVerifyStart(_ any, acknowledgement any, identity string) error {
	if jsondoc.Get(acknowledgement, "sessionId") != identity {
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
	if !jsondoc.ValuesEqual(workspace, requestWorkspace) {
		return nil, nil, &blockedError{message: prefix + "_RECONCILE: workspace changed"}
	}
	return identity, request, nil
}

// acpSessionSpec is one ACP platform's session contract: how the host child
// launches (argv plus the transport's hooks), the error-family prefix, the
// create's additional-server list (nil is the empty list), the capability
// gate over the host's initialize answer, and how it reports malformed model
// output (nil when it never does).
type acpSessionSpec struct {
	clientCapabilities map[string]any
	prefix             string
	argv               []string
	hooks              nativeHooks
	servers            []any
	resumeSession      string
	capable            func(initialize any) error
	outputError        func(directory string) string
}

// acpSession is one live ACP host session: the client transport, the observed
// identity, the host's own handshake and create answers, and the negotiated
// selection.
type acpSession struct {
	client               *nativeClient
	spec                 acpSessionSpec
	dispatch             *nativeDispatch
	attached             bool
	identity             string
	initialize           any
	created              map[string]any
	configured           map[string]any
	options              any
	configurationVersion int
}

// connect spawns the host child under the platform's transport contract. The
// session is not protocol-started: defer close and call open.
func (d *nativeDispatch) connect(spec acpSessionSpec) (*acpSession, error) {
	classify := spec.hooks.classify
	spec.hooks.classify = func(method string, value any, params map[string]any) error {
		if method == "session/set_config_option" && params["configId"] == "model" && jsondoc.ValuesEqual(jsondoc.Get(value, "code"), -32002) {
			uri, _ := jsondoc.Get(jsondoc.Get(value, "data"), "uri").(string)
			_, available, found := strings.Cut(uri, ". Available models:")
			if strings.HasPrefix(uri, "Model not found: ") && found && strings.TrimSpace(available) == "" {
				return &blockedError{message: spec.prefix + "_MODEL_UNAVAILABLE: " + uri, host: true}
			}
		}
		if classify != nil {
			return classify(method, value, params)
		}
		return nil
	}
	client, err := newNativeClientWithEnv(spec.hooks, spec.argv, d.workspace, d.directory, d.environment)
	if err != nil {
		return nil, err
	}
	return &acpSession{client: client, spec: spec, dispatch: d}, nil
}

// open initializes the host and opens one native session. A create obtains
// its identity from the host; a resume uses its signed original identity and
// preserves the matching host response.
func (s *acpSession) open() error {
	capabilities := s.spec.clientCapabilities
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	initialize, err := s.client.request("initialize",
		map[string]any{"protocolVersion": 1, "clientCapabilities": capabilities})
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
	// ACP's open params carry the additional-server list even when the
	// platform mounts its tools elsewhere: an absent list is not an empty one.
	method := "session/new"
	params := map[string]any{"cwd": s.dispatch.workspace, "mcpServers": servers}
	if s.spec.resumeSession != "" {
		if _, supported := acpSessionCapabilities(initialize)["resume"].(map[string]any); !supported {
			return &blockedError{message: s.spec.prefix + "_CAPABILITY: ACP session resume required"}
		}
		method = acpResumeMethod
		params = acpResumeParams(s.spec.resumeSession, s.dispatch.workspace, servers)
	}
	// Configuration notifications may precede the response that acknowledges
	// their session identity. Keep those reports until that binding is known.
	var openingUpdates []map[string]any
	notification := s.client.hooks.notification
	s.client.hooks.notification = func(message any) {
		if notification != nil {
			notification(message)
		}
		if jsondoc.Get(message, "method") != "session/update" {
			return
		}
		params := jsondoc.Object(jsondoc.Get(message, "params"))
		update := jsondoc.Get(params, "update")
		if jsondoc.Get(update, "sessionUpdate") != "config_option_update" {
			return
		}
		if s.identity == "" {
			openingUpdates = append(openingUpdates, params)
		} else if params["sessionId"] == s.identity {
			s.options = update
			s.configurationVersion++
		}
	}
	created, err := s.client.request(method, params)
	if err != nil {
		return err
	}
	observed, _ := jsondoc.Get(created, "sessionId").(string)
	if s.spec.resumeSession != "" {
		if observed != "" && observed != s.spec.resumeSession {
			return &blockedError{message: s.spec.prefix + "_BINDING: ACP resume returned a different session"}
		}
		observed = s.spec.resumeSession
	}
	if observed == "" {
		return &blockedError{message: s.spec.prefix + "_BINDING: missing or changed identity"}
	}
	s.identity = observed
	s.attached = true
	// Preserve the raw host response. ACP resume does not report a sessionId.
	s.created = jsondoc.Object(created)
	s.options = s.created
	for _, params := range openingUpdates {
		if params["sessionId"] == s.identity {
			s.options = params["update"]
		}
	}
	openingUpdates = nil
	if err := awaitNativeSession("", s.client.hooks.defaultTimeoutOr(), func() nativeSelectionSnapshot {
		return acpOptionSnapshot(s.options, "model")
	}, s.advanceSelection); err != nil {
		return err
	}
	s.configured, err = acpSelection(s.options)
	return err
}

func (s *acpSession) persistIdentity() error {
	return writeAtomicJSON(filepath.Join(s.dispatch.directory, "identity.json"), map[string]any{
		"identity": s.identity, "workspace": s.dispatch.workspace,
		"selection": s.configured, "acknowledgement": s.created})
}

// configure applies requested options through native readback and records
// the session identity with the negotiated selection and the original
// create acknowledgement.
func (s *acpSession) configure() error {
	for _, name := range []string{"model", "reasoning_effort"} {
		requested, _ := jsondoc.GetOr(s.dispatch.request, name, "").(string)
		if name != "model" && requested == "" {
			continue
		}
		if err := s.configureOption(name, requested, &blockedError{message: s.spec.prefix + "_CONFIG: " + name + " selection was not applied"}); err != nil {
			return err
		}
	}
	return s.persistIdentity()
}

// acpOptionChoices reads ACP's flat or grouped choices, preserving labels.
func acpOptionChoices(options any) []host.ModelOption {
	var choices []host.ModelOption
	for _, entry := range jsondoc.List(options) {
		if nested, ok := jsondoc.Entry(entry, "options"); ok {
			choices = append(choices, acpOptionChoices(nested)...)
		} else if value := nativeSelectionString(jsondoc.Get(entry, "value")); value != "" {
			choices = append(choices, host.ModelOption{Value: value, Label: nativeSelectionString(jsondoc.Get(entry, "name"))})
		}
	}
	return choices
}

// acpOptionSnapshot reads the current value and flat or grouped ACP choices.
func acpOptionSnapshot(raw any, name string) nativeSelectionSnapshot {
	for _, option := range jsondoc.List(jsondoc.Get(raw, "configOptions")) {
		if jsondoc.Get(option, "id") != name {
			continue
		}
		current, currentReported := jsondoc.Entry(option, "currentValue")
		options, availableReported := jsondoc.Entry(option, "options")
		snapshot := nativeSelectionSnapshot{current: nativeSelectionString(current), currentReported: currentReported, availableReported: availableReported}
		for _, choice := range acpOptionChoices(options) {
			snapshot.available = append(snapshot.available, choice.Value)
		}
		return snapshot
	}
	return nativeSelectionSnapshot{}
}

func (s *acpSession) configureOption(name, requested string, notApplied error) error {
	err := awaitNativeSelection(requested, func() nativeSelectionSnapshot {
		return acpOptionSnapshot(s.options, name)
	}, s.advanceSelection, func() error {
		if requested == "" || acpOptionSnapshot(s.options, name).current == requested {
			return nil
		}
		changed, err := s.client.request("session/set_config_option",
			map[string]any{"sessionId": s.identity, "configId": name, "value": requested}, nativeUnbounded)
		if err != nil {
			return err
		}
		s.options = changed
		updated, err := acpSelection(changed)
		if err != nil {
			return err
		}
		if nativeSelectionString(updated[name]) != requested {
			return notApplied
		}
		return nil
	})
	if errors.Is(err, errNativeSelectionUnavailable) {
		return &blockedError{message: s.spec.prefix + "_CONFIG: requested " + name + " is not advertised; no fallback"}
	}
	if err != nil {
		return err
	}
	s.configured, err = acpSelection(s.options)
	return err
}

// advanceSelection consumes the original connection and identifies its bound
// session's config notifications. Configuration requests may already consume
// an update before returning a pending-selection error.
func (s *acpSession) advanceSelection(wait *time.Duration) (bool, error) {
	version := s.configurationVersion
	_, err := s.client.receive(wait)
	return version != s.configurationVersion, err
}

// turn issues one unbounded session/prompt. The caller checks its raw result
// through endTurn. A turn the platform ended because the
// model's own output was malformed is a model execution failure.
func (s *acpSession) turn() (any, error) {
	promptValue, err := mustEntry(s.dispatch.request, "prompt")
	if err != nil {
		return nil, err
	}
	promptText, isString := promptValue.(string)
	if !isString {
		return nil, fmt.Errorf("prompt must be a string")
	}
	return s.prompt(promptText)
}

func (s *acpSession) prompt(text string) (any, error) {
	response, err := s.client.request("session/prompt",
		acpPromptParams(s.identity, text),
		nativeUnbounded)
	if err != nil {
		if s.spec.outputError != nil {
			if malformed := s.spec.outputError(s.dispatch.directory); malformed != "" {
				return nil, &modelOutputError{prefix: s.spec.prefix, output: malformed}
			}
		}
		return nil, err
	}
	return response, nil
}

func acpPromptParams(identity, text string) map[string]any {
	return map[string]any{"sessionId": identity, "prompt": []any{map[string]any{"type": "text", "text": text}}}
}

// endTurn is the host's turn-end verdict: anything but its own end_turn stop
// reason is the run's refusal.
func (s *acpSession) endTurn(response any) error {
	if !jsondoc.ValuesEqual(jsondoc.Get(response, "stopReason"), "end_turn") {
		reason, _ := jsondoc.Get(response, "stopReason").(string)
		return &blockedError{message: s.spec.prefix + "_STOP: " + jsondoc.Text(jsondoc.Get(response, "stopReason")), model: reason != "" && reason != "cancelled"}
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

// close releases a still-open session when the host advertised session/close.
// A teardown failure never hides the invocation result.
func (s *acpSession) close() {
	if s.attached && acpSupportsSessionClose(s.initialize) {
		closeNativeSession(s.client, s.identity)
	}
	s.attached = false
	_ = s.client.close()
}

func acpSelectionCatalogue(raw any) host.SelectionCatalogue {
	catalogue := host.SelectionCatalogue{Source: "ACP configOptions"}
	for _, option := range jsondoc.List(jsondoc.Get(raw, "configOptions")) {
		switch jsondoc.Get(option, "id") {
		case "model":
			catalogue.Current.Model = nativeSelectionString(jsondoc.Get(option, "currentValue"))
			catalogue.Models = append(catalogue.Models, acpOptionChoices(jsondoc.Get(option, "options"))...)
		case "reasoning_effort":
			catalogue.Current.Effort = nativeSelectionString(jsondoc.Get(option, "currentValue"))
		}
	}
	catalogue.Default = catalogue.Current
	for i := range catalogue.Models {
		if catalogue.Models[i].Value != catalogue.Current.Model {
			continue
		}
		catalogue.Models[i].Efforts = []string{}
		catalogue.Models[i].DefaultEffort = catalogue.Current.Effort
		for _, option := range jsondoc.List(jsondoc.Get(raw, "configOptions")) {
			if jsondoc.Get(option, "id") == "reasoning_effort" {
				catalogue.Models[i].Efforts = jsondoc.Strings(jsondoc.Get(option, "options"), "value")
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
		interactions:    acpInteractions,

		identify: func(client *nativeClient) any {
			return client.nextCounter()
		},
		envelope: acpEnvelope,
	}
}

func checkACPSelection(request, selection any, refusal string) error {
	for _, option := range []string{"model", "reasoning_effort"} {
		requested := nativeSelectionString(jsondoc.Get(request, option))
		if requested != "" && nativeSelectionString(jsondoc.Get(selection, option)) != requested {
			return &blockedError{message: refusal}
		}
	}
	return nil
}
