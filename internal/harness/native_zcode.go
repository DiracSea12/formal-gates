package harness

// The ZCode app-server adapter. Only the ZCode protocol lives here;
// process handling, the request/reply loop, bindings and evidence come from
// native_transport. No graph imports, workflow callbacks, global configuration
// writes or model substitution. Managed roles use the registered workspace tool.
// Turn terminals require exact session/input/turn IDs; session-level prompt
// failures require the current input's accepted state revision.
//
// The app-server speaks "ZCode Protocol v1". It applies no selection of its
// own: a client names an exact provider/model reference and reads the result
// back.
//
// A launcher that starts the app-server itself is also the side that has to
// hand over the host's account provider configuration, because the agent keeps
// no registry of its own: without it the app-server reports an empty provider
// list and no current model at all. zcodeAccountProviderConfiguration rebuilds
// that overlay from the host's own provisioning index.
//
// Handing over the overlay is not enough to finish a turn. The same host asks
// its client for the request credential before every model request and
// abandons the turn when none comes back, so respond answers that one
// interaction from the same provisioning index -- see zcodeCredential().
//
// Native protocol documents use the canonical encoder; family error texts
// retain the host protocol values.

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var zcodeNative = nativeImplementation{
	nativePaths:     zcodePaths,
	login:           zcodeLogin,
	options:         []nativeOptionRule{{name: "permission_mode", words: zcodePermissionModes}},
	execute:         zcodeExecute,
	observe:         zcodeObserve,
	continuation:    zcodeContinuationEvidence,
	verifyStart:     zcodeVerifyStart,
	readTurn:        zcodeReadTurn,
	toolTurn:        semanticToolTurn(zcodeToolTurn),
	controllerInput: &nativeControllerToolInput{bind: zcodeCommandToolCall},
	interactionSpec: zcodeInteractions.lookup,
	readCalls:       zcodeNativeCalls,
	usageSource:     zcodeUsageSource,
}

// The native allowlist restricts builtin and MCP tools. The registered handler
// takes execution authority from the original issued request.
var zcodeManagedTools = []any{taskToolPrefix + nativeWorkspaceTool, taskToolPrefix + nativeSemanticTool, "AskUserQuestion"}

var zcodePermissionModes = []string{"build", "edit", "plan", "yolo", "guarded"}

// The handshake every snapshot carries. A different one means the app-server
// no longer speaks the protocol this transport was accepted against.
const zcodeProtocolName = "ZCode Protocol"

const zcodeProtocolVersion = 1

// The app-server reads its built-in provider catalogue from a file, or from
// one of two paths it derives from its own script location. A launcher may
// name that file instead; see zcodeBundledProviderCatalogue.
const zcodeBuiltinCatalogueEnv = "ZCODE_BUILTIN_PROVIDER_CONFIG_FILE"

// The app-server's own bootstrap recomputes the variable above from
// ~/.zcode/v2/runtime/provider/... unless this one is named as well, so a
// launcher that wants the agent to resolve a catalogue it named has to name
// both.
const zcodePersonalConfigEnv = "ZCODE_PERSONAL_PROVIDER_CONFIG_FILE"

const zcodePersonalConfig = "provider_config.json"

// The host's own credential store. Its key names are the host's provisioning
// index for account providers and are plaintext; its values are encrypted
// account secrets, read only by zcode_credential.mjs and never recorded.
const zcodeCredentialsFile = "credentials.json"

const zcodeAccountIdentityPrefix = "account-provider:"

const zcodeAccountIdentitySuffix = ":identity"

// The host's retained per-account credential key form. The family segment is
// the bundle's own literal; the account identity segment is URL-encoded, so it
// carries no separator, while the provider id itself may contain colons.
const zcodeAccountKeyPrefix = "account-provider:coding-plan:"

const zcodeAccountKeyInfix = ":account:"

const zcodeAccountKeySuffix = ":api-key"

// Reads the values whose key a launcher holds; system-protected ones stay sealed.
const zcodeCredentialHelper = "zcode_credential.mjs"

const zcodeCredentialHelperEnv = "FORMAL_GATES_ZCODE_CREDENTIALS"

var errZcodeCredentialUnavailable = &blockedError{
	message: "ZCODE_CREDENTIAL_UNAVAILABLE: 已经登录，但这次没有换到请求用的短期令牌，请稍后重试",
	host:    true,
}

// errZcodeNeverSignedIn is a host without any model of its own and without a
// selected account to sign in for.
var errZcodeNeverSignedIn = &blockedError{
	message: "ZCODE_LOGIN_REQUIRED: 请先在 ZCode 里登录一次并选好个人编码套餐，再重试",
	cause:   errNativeModelUnavailable,
}

// A dispatched duty creates no scheduled task, and the host waits for every tool
// server before the first model request of a turn that may not create one.
var zcodeSchedulingTools = []any{"CronCreate", "CronUpdate", "CronDelete"}

// The host asks its client for request auth before every model request. A
// launcher that started the app-server is that client, and a turn cannot reach
// a provider without an answer. See zcodeCredential.
const zcodeRuntimeHeadersMethod = "interaction/requestProviderRuntimeHeaders"

// The account provider overlay a host delivers once provider/model are ready.
const zcodeAccountConfigMethod = "provider/updateAccountConfig"

const zcodeAccountAccessType = "zhipu-account"

// The host records its own selected plan here, as a family plus a plan kind.
const zcodeSettingFile = "setting.json"

const zcodeSettingFamilyKey = "providerFamilyDomain"

const zcodeSettingPlansKey = "providerFamilyConnectionSelections"

const zcodeAccessFamilyKey = "accountType"

const zcodeAccessModeKey = "mode"

// zcodeExpandUser expands a leading "~" against the bound home for the
// paths this adapter reads from configuration.
func zcodeExpandUser(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return path
}

// --- the provider catalogue ---------------------------------------------------

// zcodeBundledProviderCatalogue names the launcher's bundled seed only when
// neither script-relative host catalogue candidate exists. The host owns its
// active catalogue and refreshes it itself; this lookup writes no files.
func zcodeBundledProviderCatalogue(script string) string {
	directory := filepath.Dir(script)
	for _, candidate := range []string{
		filepath.Join(directory, "provider", "zcode-builtin.json"),
		filepath.Join(directory, "..", "..", "..", "..", "..", "config", "provider", "zcode-builtin.json"),
	} {
		if nativeRegularFile(candidate) {
			return ""
		}
	}
	resources := filepath.Join(filepath.Dir(directory), "config", "provider", "zcode-builtin.json")
	if nativeRegularFile(resources) {
		return resources
	}
	return ""
}

// zcodeProviderEnvironment names the provider configuration variables a
// launcher must name together. Returns nil when the
// host resolves its own catalogue, so such a host keeps its current behaviour.
func zcodeProviderEnvironment(script, data string) map[string]string {
	catalogue := zcodeBundledProviderCatalogue(script)
	if catalogue == "" {
		return nil
	}
	personal := filepath.Join(data, ".zcode", "v2", zcodePersonalConfig)
	return map[string]string{
		zcodeBuiltinCatalogueEnv: catalogue,
		zcodePersonalConfigEnv:   personal,
	}
}

// zcodePinnedCatalogue is the catalogue a launcher pinned this binding to, or
// "" for a host's own. Only a frozen launcher catalogue
// receives the account overlay; unpinned host paths do not.
func zcodePinnedCatalogue(binding map[string]any) string {
	if jsondoc.Get(binding, "cataloguePinned") != true {
		return ""
	}
	environment := jsondoc.Object(jsondoc.Get(binding, "environment"))
	catalogue, _ := jsondoc.GetOr(environment, zcodeBuiltinCatalogueEnv, "").(string)
	return catalogue
}

// --- capture, credentials and the client hooks --------------------------------

// zcodePaths binds zcode to the node binary and the app-server script it will
// execute. The catalogue is host configuration the host refreshes on its own,
// so it is named in the launch environment but not proofed like an executed
// binary.
var zcodePaths = nativePaths{
	provider: "zcode", program: zcodeProgram, locate: zcodeLocate, bind: zcodeBind,
	settings: []nativeSetting{
		{name: "zcodeDataBaseDir", variable: "ZCODE_DATA_BASE_DIR"},
		{name: "zcodeBuiltinCatalogue", variable: zcodeBuiltinCatalogueEnv, optional: true},
		{name: "zcodePersonalConfig", variable: zcodePersonalConfigEnv, optional: true},
		{name: "zcodeCredentialStore", variable: zcodeCredentialHelperEnv},
	},
}

// zcodeInstalledDesktop is the installed desktop program, or "".
func zcodeInstalledDesktop() string {
	if launcher, _, err := nativeExecutablePath("ZCode"); err == nil && zcodeDesktopCommand(resolveNativePath(launcher)) {
		return resolveNativePath(launcher)
	}
	if installed := nativeInstalledExecutable("ZCode", "ZCode.exe"); installed != "" || runtime.GOOS != "darwin" {
		return installed
	}
	bundle := filepath.Join("Applications", "ZCode.app", "Contents", "MacOS", "ZCode")
	if system := filepath.Join("/", bundle); nativeRegularFile(system) {
		return system
	}
	if home, err := os.UserHomeDir(); err == nil && nativeRegularFile(filepath.Join(home, bundle)) {
		return filepath.Join(home, bundle)
	}
	return ""
}

// zcodeDesktopScript is the CLI script bundled with the desktop program.
func zcodeDesktopScript(launcher string) string {
	resources := "resources"
	if runtime.GOOS == "darwin" {
		resources = filepath.Join("..", "Resources")
	}
	return filepath.Join(filepath.Dir(launcher), resources, "glm", "zcode.cjs")
}

func zcodeDesktopCommand(launcher string) bool {
	return nativeRegularFile(zcodeDesktopScript(launcher))
}

// zcodeLaunchPath selects the configured program or the standalone CLI, and
// otherwise the desktop program with its bundled script.
func zcodeLaunchPath(executable string, installedDesktop func() string) (launch, script, source string, err error) {
	if executable == "" || executable == "node" {
		executable = "zcode"
	}
	desktop := ""
	launch, source, err = nativeCLIOnly(executable, zcodeDesktopCommand, func() bool {
		desktop = installedDesktop()
		return desktop != ""
	}, "zcode")
	if err == host.ErrNativeProgramRecognized {
		launch, source, err = desktop, "installed desktop", nil
		if desktop == "" {
			// The configured program, or the one on PATH, is the desktop program.
			launch, source, err = nativeExecutablePath(executable)
			launch = resolveNativePath(launch)
		}
		script = zcodeDesktopScript(launch)
	}
	if err != nil {
		return "", "", "", &blockedError{message: "ZCODE_UNAVAILABLE: native CLI is unavailable: " + err.Error()}
	}
	return launch, script, source, nil
}

// zcodeFrozen reports settings that already name their catalogue selection;
// the catalogue variables of the current process no longer apply to them.
func zcodeFrozen(native map[string]string) bool {
	_, frozen := native["zcodeCataloguePinned"]
	return frozen
}

func zcodeProgram(native map[string]string) (nativeFound, error) {
	if zcodeFrozen(native) {
		return nil, nil
	}
	executable := native["zcodeExecutable"]
	script := nativeOrigin{native["zcodeScript"], "configured"}
	if script.value == "" {
		script = nativeOrigin{os.Getenv("FORMAL_GATES_ZCODE_SCRIPT"), "FORMAL_GATES_ZCODE_SCRIPT"}
	}
	if script.value == "" {
		launch, desktopScript, source, err := zcodeLaunchPath(executable, zcodeInstalledDesktop)
		if err != nil {
			return nil, err
		}
		return nativeFound{"zcodeExecutable": {resolveNativePath(launch), source}, "zcodeScript": {desktopScript, source}}, nil
	}
	script.value = resolveNativePath(zcodeExpandUser(script.value))
	launch, source, err := nativeExecutablePath(executable)
	if err != nil || !nativeRegularFile(script.value) {
		return nil, &blockedError{message: "ZCODE_UNAVAILABLE: node or app-server script missing"}
	}
	return nativeFound{"zcodeExecutable": {resolveNativePath(launch), source}, "zcodeScript": script}, nil
}

func zcodeLocate(native map[string]string, homeChosen bool) (nativeFound, error) {
	if zcodeFrozen(native) {
		return nil, nil
	}
	data := nativeOrigin{native["zcodeHome"], "zcodeHome"}
	if configured := strings.TrimSpace(os.Getenv("ZCODE_DATA_BASE_DIR")); configured != "" && !homeChosen {
		data = nativeOrigin{resolveNativePath(configured), "ZCODE_DATA_BASE_DIR"}
	}
	fromVariable := func(variable, otherwise string) nativeOrigin {
		if value := strings.TrimSpace(os.Getenv(variable)); value != "" {
			return nativeOrigin{value, variable}
		}
		return nativeOrigin{"", otherwise}
	}
	catalogue := fromVariable(zcodeBuiltinCatalogueEnv, "host resolves catalogue")
	personal := fromVariable(zcodePersonalConfigEnv, "host resolves catalogue")
	pinned := "false"
	var bundled map[string]string
	if script := native["zcodeScript"]; script != "" {
		bundled = zcodeProviderEnvironment(script, data.value)
	}
	if bundled != nil {
		// The native bootstrap accepts a complete provider pair as its runtime
		// paths. A bundled seed fills only a missing pair.
		if catalogue.value == "" || personal.value == "" {
			catalogue = nativeOrigin{resolveNativePath(bundled[zcodeBuiltinCatalogueEnv]), "zcodeScript"}
			personal = nativeOrigin{bundled[zcodePersonalConfigEnv], "zcodeDataBaseDir"}
		}
		pinned = "true"
	}
	credentials := fromVariable(zcodeCredentialHelperEnv, "zcodeDataBaseDir")
	if credentials.value == "" {
		credentials.value = filepath.Join(data.value, ".zcode", "v2", zcodeCredentialsFile)
	}
	credentials.value = resolveNativePath(credentials.value)
	return nativeFound{
		"zcodeDataBaseDir": data, "zcodeBuiltinCatalogue": catalogue, "zcodePersonalConfig": personal,
		"zcodeCredentialStore": credentials, "zcodeCataloguePinned": {pinned, "zcodeScript"},
	}, nil
}

func zcodeBind(native map[string]string, binding map[string]any) error {
	pinned := native["zcodeCataloguePinned"]
	if pinned != "true" && pinned != "false" {
		return &blockedError{message: "ZCODE_CONFIG: frozen catalogue selection required"}
	}
	binding["cataloguePinned"] = pinned == "true"
	if zcodeDesktopCommand(native["zcodeExecutable"]) {
		// Electron's official switch: the desktop program runs a script as Node.
		jsondoc.Object(binding["environment"])["ELECTRON_RUN_AS_NODE"] = "1"
	}
	return nil
}

// zcodeLaunchEnvironment is the bound launch environment (launch_environment);
// zcode passes no extra child variables.
func zcodeLaunchEnvironment(binding map[string]any) map[string]string {
	environment := map[string]string{}
	for key, value := range jsondoc.Object(jsondoc.Get(binding, "environment")) {
		if text, isString := value.(string); isString {
			environment[key] = text
		}
	}
	return environment
}

// zcodeCredentialHelperPath resolves the package-owned host credential helper.
func zcodeCredentialHelperPath(directory string) (string, error) {
	root, err := nativePackageRoot(directory)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "internal", "harness", zcodeCredentialHelper), nil
}

// zcodeCredential returns the request credential from the login store the
// environment names, or "" when that store has no usable login for the provider.
//
// The app-server holds no account credential it can spend on its own: in host
// mode its provider runtime headers port reports
// shouldRefreshBeforeModelRequest() === true unconditionally, so before every
// model request it asks the client for the request auth and abandons the turn
// when the reply carries none. A launcher that spawned the app-server is that
// client, so supplying the credential the host itself provisioned is part of
// starting it, not a substitution of its choice.
//
// The account is the host's own current one: the identity entry a login
// wrote, or, when no identity entry exists, the desktop OAuth login's current
// family and user_info id, for which accountType -- the provider's
// access.accountType, or the request's own accountAccess value -- has to be
// carried. Only this account's own provisioned value is read, through the
// supported cipher (see zcode_credential.mjs); a protected value counts as no
// login. The value is never returned into
// evidence -- answers go through the reply loop, which records the method and
// the status only -- and is never logged, written or reported by this
// transport.
func zcodeCredential(directory, node, provider, accountType string, environment map[string]string, helperArgs ...string) (secret string, expiresAt int64, err error) {
	if provider == "" || environment[zcodeCredentialHelperEnv] == "" {
		return "", 0, nil
	}
	helper, helperErr := zcodeCredentialHelperPath(directory)
	if helperErr != nil || !nativeRegularFile(helper) {
		return "", 0, nil
	}
	var stdout bytes.Buffer
	args := []string{helper, provider, environment[zcodeCredentialHelperEnv], accountType}
	for len(helperArgs) < 2 {
		helperArgs = append(helperArgs, "")
	}
	args = append(args, helperArgs...)
	format, _ := json.Marshal([]string{zcodeAccountKeyPrefix, zcodeAccountKeyInfix, zcodeAccountKeySuffix, zcodeAccountIdentityPrefix, zcodeAccountIdentitySuffix, filepath.Join(environment["ZCODE_DATA_BASE_DIR"], ".zcode", "v2", zcodeSettingFile)})
	args = append(args, string(format))
	cmd := nativeCommand(append([]string{node}, args...), "", environment)
	cmd.Stdout = &stdout
	// Credential helper stderr is discarded and never recorded.
	if err := cmd.Start(); err != nil {
		return "", 0, nil
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 4 {
			return "", 0, errZcodeCredentialUnavailable
		}
	case <-time.After(60 * time.Second):
		// A timed-out credential helper is killed and returns no credential.
		_ = cmd.Process.Kill()
		<-done
		return "", 0, errZcodeCredentialUnavailable
	}
	var credential struct {
		Secret    string `json:"secret"`
		ExpiresAt int64  `json:"expiresAt"`
	}
	if json.Unmarshal(stdout.Bytes(), &credential) != nil {
		return "", 0, nil
	}
	return credential.Secret, credential.ExpiresAt, nil
}

type zcodeCredentialEntry struct {
	secret                 string
	expiresAt              int64
	storeTime, settingTime time.Time
}

// requestAuth reads the user's own login first and then the plugin's.
func (z *zcodeClient) requestAuth(provider, family, mode string) (string, error) {
	environments, err := z.loginEnvironments()
	for _, environment := range environments {
		secret, failure := z.storedAuth(environment, provider, family, mode)
		if secret != "" {
			return secret, nil
		}
		if failure != nil {
			err = failure
		}
	}
	return "", err
}

func (z *zcodeClient) storedAuth(environment map[string]string, provider, family, mode string) (string, error) {
	store := environment[zcodeCredentialHelperEnv]
	stamp := func(path string) time.Time {
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}
		}
		return info.ModTime()
	}
	storeTime, settingTime := stamp(store), stamp(filepath.Join(z.hostData, ".zcode", "v2", zcodeSettingFile))
	key := [4]string{store, provider, family, mode}
	entry, ok := z.credentials[key]
	if ok && entry.storeTime.Equal(storeTime) && entry.settingTime.Equal(settingTime) && (entry.expiresAt == 0 || time.Now().Unix() < entry.expiresAt) {
		return entry.secret, nil
	}
	secret, expiresAt, err := zcodeCredential(z.directory, z.executable, provider, family, environment, z.script, mode)
	if secret != "" {
		if z.credentials == nil {
			z.credentials = map[[4]string]zcodeCredentialEntry{}
		}
		z.credentials[key] = zcodeCredentialEntry{secret, expiresAt, storeTime, settingTime}
	}
	return secret, err
}

// zcodeClient is ZCode's adapter state around the shared transport: the bound
// session identity and the events its notification hook committed. The events slice is a receive
// buffer, not a transcript: the execution loop clears each slot as it reads
// the event and resets the drained buffer before waiting for more, and
// native-events.jsonl is the only durable record of the whole turn.
type zcodeClient struct {
	executable              string
	script                  string
	environment             map[string]string
	hostData                string
	client                  *nativeClient
	directory               string
	identity                string
	events                  []map[string]any
	credentials             map[[4]string]zcodeCredentialEntry
	settings                map[string]any
	capabilitiesUnsupported bool
	// signsIn is a launch whose accounts this program knows and signs in to.
	signsIn bool
}

// zcodePermissionMethod and zcodeUserInputMethod are the two client-directed
// requests this transport holds for a user decision: the tool-call
// permission gate and the structured user input (AskUserQuestion, plan-mode
// approval). Neither is ever a process approval.
const zcodePermissionMethod = "interaction/requestPermission"

const zcodeUserInputMethod = "interaction/requestUserInput"

// zcodeInteractionRequestID names a held request independently of delivery frame IDs.
// Re-announcements retain params.requestId and may use a new frame ID.
func zcodeInteractionRequestID(params map[string]any, frameID any) (string, error) {
	if id, isString := jsondoc.Get(params, "requestId").(string); isString && id != "" {
		return id, nil
	}
	return "", &blockedError{message: "ZCODE_INTERACTION: reverse request carries no requestId"}
}

var zcodeInteractions = nativeInteractionSpecs{zcodePermissionInteraction, zcodeUserInputInteraction}

// zcodePermissionInteraction declares the permission request's frame contract,
// reverse-read from the app-server bundle:
//
//   - Request params (zcode.cjs protocol schema LBi): {requestId, sessionId,
//     turnId?, toolCallId, toolName, reason, riskLevel: low|medium|high|
//     critical, input, origin?, options: [{optionId, kind, name,
//     description?, response}].min(1)} - each option carries its own response,
//     the decision object that option stands for (schema XZe declares
//     response: jL).
//   - Reply (the request's result schema jL, exported as
//     zcodePermissionResponseSchema): a STRICT {decision:
//     allow|deny|escalate|modify, reason?, modifiedInput?,
//     permissionUpdates?} - no optionId, no freeText member exists at this
//     boundary (the optionId/freeText mapping is the host's internal
//     v4AnswerToPermissionResponse for its desktop registry, not the wire).
//     So the protocol-conformant "chose this option" reply is that option's
//     own response object, verbatim.
//   - Cancel: jL has no cancelled member. The protocol's cancellation is the
//     error reply - resolveClientRequest routes an {id, error} frame to
//     rejectClientRequest, and the host's own abort path uses code -32021
//     ("Client request cancelled: <method>"); this reply answers with exactly
//     that code family.
var zcodePermissionInteraction = nativeInteractionSpec{
	method:    zcodePermissionMethod,
	requestID: zcodeInteractionRequestID,
	project: func(record map[string]any) nativeInteractionProjection {
		projection := nativeInteractionProjection{permission: true}
		for i, option := range jsondoc.List(record["options"]) {
			kind := jsondoc.Get(option, "kind")
			decision := jsondoc.Get(jsondoc.Get(option, "response"), "decision")
			switch {
			case kind == "allow_once" && decision == "allow" && projection.allowOnce == 0:
				projection.allowOnce = i + 1
			case kind == "deny" && decision == "deny" && projection.rejectOnce == 0:
				projection.rejectOnce = i + 1
			}
		}
		return projection
	},
	summary: func(params map[string]any) string {
		toolName := jsondoc.Text(jsondoc.Get(params, "toolName"))
		reason := jsondoc.Text(jsondoc.Get(params, "reason"))
		if toolName != "" && toolName != "null" && reason != "" && reason != "null" {
			return toolName + ": " + reason
		}
		if reason != "" && reason != "null" {
			return reason
		}
		return "permission request"
	},
	options: func(params map[string]any) any { return jsondoc.Get(params, "options") },
	body: func(params map[string]any) map[string]any {
		// The operation being approved: the host's own tool name and input
		// record, so the displayed request says what a vote authorizes (the
		// reason already rides the summary).
		return nativePickParams(params, "toolName", "input")
	},
	reply: func(params map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel {
			return map[string]any{"error": map[string]any{
				"code":    -32021,
				"message": "Client request cancelled: interaction/requestPermission"}}, nil
		}
		for _, option := range jsondoc.List(jsondoc.Get(params, "options")) {
			if !jsondoc.ValuesEqual(jsondoc.Get(option, "optionId"), choice.OptionID) {
				continue
			}
			response := jsondoc.Get(option, "response")
			if response == nil {
				return nil, &blockedError{message: "ZCODE_INTERACTION: the host option carries no response object"}
			}
			return map[string]any{"result": response}, nil
		}
		return nil, &blockedError{message: "ZCODE_INTERACTION: option is not one the host offered: " + choice.OptionID}
	},
}

// ZCode's user-input frame carries options by value. An accepted response
// returns one answer or an answers map keyed by the original question text.
// Multi-select answers carry the selected values as an array. AskUserQuestion
// accepts notes keyed by question text in content.annotations. Decline and
// cancel are distinct actions.
var zcodeUserInputInteraction = nativeInteractionSpec{
	method:    zcodeUserInputMethod,
	requestID: zcodeInteractionRequestID,
	project: func(record map[string]any) nativeInteractionProjection {
		questions := jsondoc.List(record["questions"])
		askUserQuestion := record["toolName"] == "AskUserQuestion"
		return nativeInteractionProjection{
			questions: questions, optionKey: "value", multiSelectKey: "multiSelect", decline: true,
			freeText: func(question any) bool {
				return askUserQuestion || len(jsondoc.List(jsondoc.Get(question, "options"))) == 0
			},
			encode: func(responses []nativeQuestionAnswer) any {
				answers := map[string]any{}
				annotations := map[string]any{}
				for i, question := range questions {
					name := jsondoc.Text(jsondoc.Get(question, "question"))
					response := responses[i]
					if len(response.Options) > 0 && response.Text != "" {
						annotations[name] = map[string]any{"notes": response.Text}
						response.Text = ""
					}
					values := response.values()
					var value any = values[0]
					if jsondoc.Get(question, "multiSelect") == true {
						value = values
					}
					answers[name] = value
				}
				content := map[string]any{}
				if len(questions) == 1 {
					content["answer"] = answers[jsondoc.Text(jsondoc.Get(questions[0], "question"))]
				} else {
					content["answers"] = answers
				}
				if len(annotations) > 0 {
					content["annotations"] = annotations
				}
				return content
			},
		}
	},
	summary: func(params map[string]any) string {
		// The question bodies are what the user actually answers, so they are
		// the summary; the generic prompt only titles them and never replaces
		// them. Every question is kept.
		questions := []string{}
		for _, question := range jsondoc.List(jsondoc.Get(params, "questions")) {
			if text := jsondoc.Text(jsondoc.Get(question, "question")); text != "" && text != "null" {
				questions = append(questions, text)
			}
		}
		prompt := jsondoc.Text(jsondoc.Get(params, "prompt"))
		if prompt == "null" {
			prompt = ""
		}
		switch {
		case len(questions) == 0 && prompt != "":
			// The host named no questions; its prompt is all it said.
			return prompt
		case len(questions) == 0:
			return "user input request"
		case prompt != "":
			return prompt + ": " + strings.Join(questions, "; ")
		default:
			return strings.Join(questions, "; ")
		}
	},
	options: func(params map[string]any) any {
		questions := jsondoc.List(jsondoc.Get(params, "questions"))
		if len(questions) != 1 {
			return []any{}
		}
		options := jsondoc.List(jsondoc.Get(questions[0], "options"))
		if options == nil {
			return []any{}
		}
		return options
	},
	body: func(params map[string]any) map[string]any {
		return nativePickParams(params, "toolName", "prompt", "questions")
	},
	reply: func(params map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Decline {
			return map[string]any{"result": map[string]any{"action": "decline"}}, nil
		}
		if choice.Cancel {
			return map[string]any{"result": map[string]any{"action": "cancel"}}, nil
		}
		if choice.Answers != nil {
			return map[string]any{"result": map[string]any{"action": "accept", "content": choice.Answers}}, nil
		}
		questions := jsondoc.List(jsondoc.Get(params, "questions"))
		if len(questions) != 1 {
			return nil, &blockedError{message: "ZCODE_INTERACTION: an option answer needs exactly one question"}
		}
		for _, option := range jsondoc.List(jsondoc.Get(questions[0], "options")) {
			if jsondoc.ValuesEqual(jsondoc.Get(option, "value"), choice.OptionID) {
				return map[string]any{"result": map[string]any{
					"action":  "accept",
					"content": map[string]any{"answer": choice.OptionID}}}, nil
			}
		}
		return nil, &blockedError{message: "ZCODE_INTERACTION: option is not one the host offered: " + choice.OptionID}
	},
}

// newZcodeClient spawns the app-server with ZCode's transport configuration:
// argv [executable, script?, --cwd, workspace, app-server], 60-second RPC
// acknowledgements, and the plain {id, method, params} shape. Turn completion
// waits without a deadline. The two user-decision interactions are
// held; the machine-answerable ones stay in respond.
func newZcodeClient(launch map[string]any, workspace, directory string, environment map[string]string) (*zcodeClient, error) {
	executableValue, err := mustEntry(launch, "executable")
	if err != nil {
		return nil, err
	}
	z := &zcodeClient{executable: jsondoc.Text(executableValue), script: jsondoc.Text(launch["script"]), hostData: environment["ZCODE_DATA_BASE_DIR"], environment: environment, directory: directory}
	z.client, err = newNativeClientWithEnv(nativeHooks{
		transportPrefix: "ZCODE_TRANSPORT",
		requestPrefix:   "ZCODE_NATIVE",
		defaultTimeout:  60 * time.Second,
		bounded:         true,
		interactions:    zcodeInteractions,
		classify: func(method string, value any, _ map[string]any) error {
			if method == "runtime/capabilities" {
				z.capabilitiesUnsupported = jsondoc.ValuesEqual(jsondoc.Get(value, "code"), nativeUnsupportedMethod)
			}
			return nil
		},

		respond:       z.respond,
		notification:  z.notification,
		recordRequest: zcodeInputRequest,
	}, nativeArgv(launch, "--cwd", workspace, "app-server"),
		workspace, directory, environment)
	if err != nil {
		return nil, err
	}
	return z, nil
}

// request delegates to the shared request/reply loop.
func (z *zcodeClient) request(method string, params map[string]any) (any, error) {
	return z.client.request(method, params)
}

// respond is ZCode's client-directed reply table: the three
// machine-answerable interactions. The two user decisions
// (interaction/requestPermission, interaction/requestUserInput) never reach
// here - the transport's interaction specs hold them for a user decision
// - and every other method keeps the default -32601 refusal.
func (z *zcodeClient) respond(method string, params any) (*nativeReply, error) {
	switch method {
	case "session/requestRuntimePreferences":
		// ZCode defines this response as its native compatibility fallback: the
		// host then keeps its own preferences instead of ours.
		return &nativeReply{
			payload: map[string]any{"error": map[string]any{
				"code":    nativeUnsupportedMethod,
				"message": "Use native runtime preferences fallback"}},
			status: "native-default-fallback"}, nil
	case "interaction/requestOfficialMcpAuthHeaders":
		// No desktop authentication port is available on this connection.
		return &nativeReply{
			payload: map[string]any{"result": map[string]any{
				"ok": false, "reason": "official_auth_unavailable"}},
			status: "official_auth_unavailable"}, nil
	case zcodeRuntimeHeadersMethod:
		// The one interaction with a machine answer: the credential this host
		// provisioned for the provider it is about to call. Answered from the
		// host's own index rather than refused, because in host mode the host
		// cannot reach a provider without it. When the host has no such
		// credential the reply says so and the host reports the failure itself,
		// so a missing credential is never laundered into a denied turn.
		provider, _ := jsondoc.Get(params, "providerId").(string)
		// accountAccess carries the provider's family the same way the
		// catalogue's access rules do; without it only an identity entry names
		// the account.
		accountType, _ := jsondoc.Get(jsondoc.Get(params, "accountAccess"), "accountType").(string)
		secret, err := z.requestAuth(provider, accountType, jsondoc.Text(jsondoc.Get(jsondoc.Get(params, "accountAccess"), "mode")))
		if secret == "" {
			message := "ZCODE_LOGIN_REQUIRED: 登录已失效，请运行 zcode login 重新登录，或把 zcodeExecutable 设为 ZCode 桌面程序来使用套餐"
			if z.signsIn {
				message = "ZCODE_LOGIN_REQUIRED: 登录已失效，重新执行时会自动打开登录页"
			}
			if err != nil {
				message = err.Error()
			}
			return &nativeReply{
				payload: map[string]any{"result": map[string]any{
					"headersApplied": false,
					"errorMessage":   message}},
				status: "provider-runtime-headers-unavailable"}, nil
		}
		return &nativeReply{
			payload: map[string]any{"result": map[string]any{
				"headersApplied": true,
				"requestAuth":    map[string]any{"apiKey": secret}}},
			status: "provider-runtime-headers-applied"}, nil
	}
	return nil, nil
}

// notification retains root events for the live turn. The transport records all frames.
func (z *zcodeClient) notification(message any) {
	event := zcodeRootEvent(message, z.identity)
	if event == nil {
		return
	}
	if jsondoc.Get(message, "method") == "state.updated" {
		if z.settings == nil {
			z.settings = map[string]any{}
		}
		maps.Copy(z.settings, jsondoc.Object(event["patch"]))
	}
	z.events = append(z.events, event)
}

// --- the selection mechanism --------------------------------------------------

// zcodeReference is the exact provider/model reference a bound selection names
// (reference). A bare model name cannot be resolved: this version exposes no
// catalogue to resolve it against, so borrowing another provider's identity is
// not possible and would be a substitution anyway.
func zcodeReference(value string) (map[string]any, error) {
	if value == "" {
		return nil, nil
	}
	decoded, err := jsondoc.Decode([]byte(value))
	if err != nil {
		return nil, &blockedError{message: "ZCODE_CONFIG: a bound selection must name a provider and a model"}
	}
	ref, isObject := decoded.(map[string]any)
	if !isObject || !sameKeySet(ref, []string{"providerId", "modelId"}) {
		return nil, &blockedError{message: "ZCODE_CONFIG: a bound selection must name exactly one provider and model"}
	}
	return ref, nil
}

// zcodeSelectedModel is the exact native selection the host reports, or nil if
// it reports none. The identity this transport binds -- and
// hands back to a later run -- is exactly one provider and one model; a
// selection the host does not report stays absent rather than being filled in
// from its defaults.
func zcodeSelectedModel(snapshot any) map[string]any {
	settings := jsondoc.Object(jsondoc.Get(snapshot, "settings"))
	current, isObject := jsondoc.GetOr(jsondoc.Object(jsondoc.Get(settings, "model")), "current", nil).(map[string]any)
	if !isObject {
		return nil
	}
	ref := map[string]any{"providerId": current["providerId"], "modelId": current["modelId"]}
	for _, value := range ref {
		text, isString := value.(string)
		if !isString || text == "" {
			return nil
		}
	}
	return ref
}

// zcodeSelection is the recorded selection: the host's own reported values,
// never our wish (selection).
func zcodeSelection(snapshot any) map[string]any {
	model := zcodeSelectedModel(snapshot)
	modelText := ""
	if model != nil {
		if encoded, err := jsondoc.CanonicalJSON(model); err == nil {
			modelText = string(encoded)
		}
	}
	settings := jsondoc.Object(jsondoc.Get(snapshot, "settings"))
	thought := jsondoc.Object(jsondoc.GetOr(settings, "thoughtLevel", nil))
	// The effort is the host's own level name (a string the likes of "low"),
	// or nothing: a host that reports no level -- or a value that is not a
	// level name -- expresses no preference here.
	effort := any("")
	if current, isString := jsondoc.GetOr(thought, "current", "").(string); isString && current != "" {
		effort = current
	}
	return map[string]any{"model": modelText, "reasoning_effort": effort}
}

// zcodeAdvertisedModels is every exact reference the host currently
// advertises to this client (advertised_models).
func zcodeAdvertisedModels(snapshot any) []string {
	settings := jsondoc.Object(jsondoc.Get(snapshot, "settings"))
	available := jsondoc.List(jsondoc.GetOr(jsondoc.Object(jsondoc.Get(settings, "model")), "available", []any{}))
	advertised := []string{}
	for _, entry := range available {
		object, isObject := entry.(map[string]any)
		if !isObject {
			continue
		}
		ref, isDict := object["ref"].(map[string]any)
		if !isDict || !sameKeySet(ref, []string{"providerId", "modelId"}) {
			continue
		}
		encoded, err := jsondoc.CanonicalJSON(ref)
		if err != nil {
			continue
		}
		advertised = append(advertised, string(encoded))
	}
	return advertised
}

// zcodeAdvertisedReasoning is the reasoning levels the host itself advertises
// for one exact reference (advertised_reasoning). session/setModel requires an
// object with options.reasoningLevel and refuses unadvertised levels. When the
// host names no default, it selects the first advertised level.
func zcodeAdvertisedReasoning(snapshot any, ref map[string]any) map[string]any {
	settings := jsondoc.Object(jsondoc.Get(snapshot, "settings"))
	available := jsondoc.List(jsondoc.GetOr(jsondoc.Object(jsondoc.Get(settings, "model")), "available", []any{}))
	for _, entry := range available {
		object, isObject := entry.(map[string]any)
		if !isObject || !jsondoc.ValuesEqual(object["ref"], ref) {
			continue
		}
		reasoning, _ := object["reasoning"].(map[string]any)
		levels := []any{}
		for _, level := range jsondoc.List(jsondoc.GetOr(reasoning, "levels", nil)) {
			levelObject, isDict := level.(map[string]any)
			if !isDict {
				continue
			}
			value, isString := levelObject["value"].(string)
			if isString && value != "" {
				levels = append(levels, value)
			}
		}
		advertisedDefault := jsondoc.Get(reasoning, "defaultLevel")
		chosen := any("")
		switch {
		case zcodeContainsValue(levels, advertisedDefault):
			chosen = advertisedDefault
		case len(levels) > 0:
			chosen = levels[0]
		}
		return map[string]any{"levels": levels, "default": chosen}
	}
	return map[string]any{"levels": []any{}, "default": ""}
}

// zcodeContainsValue reports value membership in a decoded list.
func zcodeContainsValue(values []any, want any) bool {
	for _, value := range values {
		if jsondoc.ValuesEqual(value, want) {
			return true
		}
	}
	return false
}

// zcodeBoundModel is the exact model selection to apply, carrying the
// reasoning level with it (bound_model). A bound selection names one exact
// provider/model; the level is not part of that identity, so it comes from the
// request when one was asked for and from the host's own advertised values
// otherwise. A model that advertises no levels is left exactly as it was
// bound.
func zcodeBoundModel(snapshot any, wanted map[string]any, effort string) map[string]any {
	if wanted == nil {
		return nil
	}
	reported := zcodeAdvertisedReasoning(snapshot, wanted)
	// The level is the requested effort, else the host's own advertised
	// default; either way it is a level name, and "" names none.
	level := effort
	if level == "" {
		level, _ = reported["default"].(string)
	}
	out := map[string]any{}
	for key, value := range wanted {
		out[key] = value
	}
	if level != "" {
		out["options"] = map[string]any{"reasoningLevel": level}
	}
	return out
}

// --- the account provider overlay ---------------------------------------------

// zcodeBuiltinProviderRevision is the revision the app-server answers with for
// this catalogue. It is `<catalogue revision>`
// plus the sha256 of the catalogue's resolved path, not of its contents.
// ProviderRegistryService abandons an account refresh whose
// basedOnZCodeBuiltinRevision differs from it, which is why a launcher that
// hands over account configuration has to own the path the agent resolves.
func zcodeBuiltinProviderRevision(catalogue string) (string, error) {
	resolved := zcodeExpandUser(catalogue)
	if absolute, err := filepath.Abs(resolved); err == nil {
		resolved = absolute
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read the named provider catalogue " + resolved}
	}
	document, err := jsondoc.Decode(data)
	if err != nil {
		return "", &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read the named provider catalogue " + resolved}
	}
	revision := jsondoc.Get(document, "revision")
	isRevision := false
	switch typed := revision.(type) {
	case string:
		isRevision = typed != ""
	case json.Number:
		isRevision = isIntegerLiteral(typed)
	}
	if !isRevision {
		return "", &blockedError{message: "ZCODE_ACCOUNT_CONFIG: the named provider catalogue has no revision: " + resolved}
	}
	sum := sha256.Sum256([]byte(resolved))
	return fmt.Sprintf("zcode-builtin:%s:%s", jsondoc.Text(revision), hex.EncodeToString(sum[:])), nil
}

// zcodeCatalogueAccountRules is every account provider the named catalogue
// declares, mapped to its access rule (catalogue_account_rules).
func zcodeCatalogueAccountRules(catalogue string) (map[string]any, error) {
	data, err := os.ReadFile(catalogue)
	if err != nil {
		return nil, &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read provider rules from " + catalogue}
	}
	document, err := jsondoc.Decode(data)
	if err != nil {
		return nil, &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read provider rules from " + catalogue}
	}
	rules, err := mustEntry(jsondoc.Get(document, "config"), "providerConfigRules")
	if err != nil {
		return nil, &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read provider rules from " + catalogue}
	}
	rules, err = mustEntry(rules, "providerRules")
	if err != nil {
		return nil, &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read provider rules from " + catalogue}
	}
	declared := map[string]any{}
	for _, rule := range jsondoc.List(rules) {
		object, isObject := rule.(map[string]any)
		if !isObject {
			continue
		}
		provider, isString := object["providerId"].(string)
		access, isDict := jsondoc.GetOr(jsondoc.Object(jsondoc.Get(rule, "config")), "access", nil).(map[string]any)
		if isString && provider != "" && isDict && jsondoc.ValuesEqual(access["type"], zcodeAccountAccessType) {
			declared[provider] = access
		}
	}
	return declared, nil
}

// zcodeHostSelectedAccountProvider is the provisioned account provider the
// host itself has selected, or "".
//
// The host records its plan choice as a family and a plan kind, and the
// catalogue declares each account provider's own family and mode, so the two
// are matched on those declared fields -- never on the spelling of a provider
// id. The setting is host user-interface state that the agent does not depend
// on, so a missing or unreadable one means only that this host expresses no
// preference.
func zcodeHostSelectedAccountProvider(declared map[string]any, provisioned []string, home string) (string, error) {
	if len(provisioned) == 0 {
		return "", nil
	}
	settingPath := filepath.Join(home, ".zcode", "v2", zcodeSettingFile)
	setting := any(nil)
	if data, err := os.ReadFile(settingPath); err == nil {
		setting, _ = jsondoc.Decode(data)
	}
	settingObject, isObject := setting.(map[string]any)
	if !isObject {
		return "", nil
	}
	family, familyIsString := settingObject[zcodeSettingFamilyKey].(string)
	if !familyIsString {
		return "", nil
	}
	kind := any(nil)
	if plans, isDict := settingObject[zcodeSettingPlansKey].(map[string]any); isDict {
		kind = jsondoc.Get(jsondoc.Object(jsondoc.Get(plans, family)), "kind")
	}
	kindText, kindIsString := kind.(string)
	if !kindIsString {
		return "", nil
	}
	for _, provider := range provisioned {
		access := jsondoc.Object(declared[provider])
		if jsondoc.ValuesEqual(access[zcodeAccessFamilyKey], family) && jsondoc.ValuesEqual(access[zcodeAccessModeKey], kindText) {
			return provider, nil
		}
	}
	return "", nil
}

// zcodeStoreKeyOrder lists the credential store's key names in document order.
// The store's values are encrypted account secrets and are never read.
func zcodeStoreKeyOrder(path string) ([]string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return nil, false, err
	}
	if delim, isDelim := token.(json.Delim); !isDelim || delim != '{' {
		return nil, true, nil
	}
	seen := map[string]bool{}
	keys := []string{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false, err
		}
		key, isString := keyToken.(string)
		if !isString {
			return nil, false, fmt.Errorf("invalid object key %v", keyToken)
		}
		var ignored any
		if err := decoder.Decode(&ignored); err != nil {
			return nil, false, err
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys, false, nil
}

// zcodeStoreAccountProvider is the account provider a credential-store key
// names, or "": the current identity a login recorded, or a retained
// per-account credential. The store's own key forms are the host's index, so
// a provider is never synthesized from an id's spelling.
func zcodeStoreAccountProvider(key string) string {
	if strings.HasPrefix(key, zcodeAccountIdentityPrefix) && strings.HasSuffix(key, zcodeAccountIdentitySuffix) {
		return strings.TrimSuffix(strings.TrimPrefix(key, zcodeAccountIdentityPrefix), zcodeAccountIdentitySuffix)
	}
	if !strings.HasPrefix(key, zcodeAccountKeyPrefix) || !strings.HasSuffix(key, zcodeAccountKeySuffix) {
		return ""
	}
	body := strings.TrimSuffix(strings.TrimPrefix(key, zcodeAccountKeyPrefix), zcodeAccountKeySuffix)
	if at := strings.LastIndex(body, zcodeAccountKeyInfix); at >= 0 {
		return body[:at]
	}
	return ""
}

// zcodeProvisionedAccountProviders is the account providers the login stores
// say are provisioned (provisioned_account_providers).
//
// Retained credential keys and the desktop's selected family/plan name the
// candidate providers; each is checked through the same credential helper.
// The bound request credential reader confirms that the current account has
// its exact secret; retained secrets for other accounts do not grant provider
// availability. Available providers accompany a failed token request so
// discovery can still use the host's other providers; a named request keeps
// only its own failure.
func zcodeProvisionedAccountProviders(known map[string]any, client *zcodeClient, wanted string) ([]string, error) {
	environments, err := client.loginEnvironments()
	if err != nil {
		return nil, err
	}
	candidates := []string{}
	for _, environment := range environments {
		store := environment[zcodeCredentialHelperEnv]
		keys, notAnIndex, err := zcodeStoreKeyOrder(store)
		if err != nil {
			return nil, &blockedError{message: "ZCODE_ACCOUNT_CONFIG: cannot read the host credential store " + store}
		}
		if notAnIndex {
			return nil, &blockedError{message: "ZCODE_ACCOUNT_CONFIG: the host credential store is not an index: " + store}
		}
		for _, key := range keys {
			if provider := zcodeStoreAccountProvider(key); provider != "" && !slices.Contains(candidates, provider) {
				candidates = append(candidates, provider)
			}
		}
	}
	// Desktop OAuth selects its account provider in settings, independently
	// of the retained account-provider API-key index.
	declared := make([]string, 0, len(known))
	for provider := range known {
		declared = append(declared, provider)
	}
	selected, err := zcodeHostSelectedAccountProvider(known, declared, client.hostData)
	if err != nil {
		return nil, err
	}
	if selected != "" && !slices.Contains(candidates, selected) {
		candidates = append(candidates, selected)
	}
	provisioned := []string{}
	var credentialFailure error
	for _, provider := range candidates {
		access, declared := known[provider]
		if !declared {
			continue
		}
		family, _ := jsondoc.Object(access)[zcodeAccessFamilyKey].(string)
		secret, err := client.requestAuth(provider, family, jsondoc.Text(jsondoc.Object(access)[zcodeAccessModeKey]))
		if err != nil && credentialFailure == nil && (wanted == "" || wanted == provider) {
			credentialFailure = err
		}
		if secret != "" {
			provisioned = append(provisioned, provider)
		}
	}
	return provisioned, credentialFailure
}

// zcodeAccountProviderConfiguration rebuilds the account provider overlay the
// host delivers, or nil.
//
// A launcher-started app-server keeps no provider registry of its own, so the
// side that starts it has to hand one over. This reports the account state the
// host already holds -- its own provisioning index -- and never grants an
// entitlement the host does not have, so a host with no provisioned account
// provider stays empty and the transport reports that as it is.
func zcodeAccountProviderConfiguration(catalogue string, wanted map[string]any, client *zcodeClient) (map[string]any, error) {
	rules, err := zcodeCatalogueAccountRules(catalogue)
	if err != nil {
		return nil, err
	}
	named, _ := jsondoc.Get(wanted, "providerId").(string)
	providers, credentialFailure := zcodeProvisionedAccountProviders(rules, client, named)
	if credentialFailure != nil && (named != "" || !errors.Is(credentialFailure, errZcodeCredentialUnavailable)) {
		return nil, credentialFailure
	}
	if len(providers) == 0 {
		return nil, credentialFailure
	}
	// The preferred provider is the one that was asked for, else the plan this
	// host itself selected, and only then the order its own credential index
	// lists.
	var current string
	var chosen string
	if slices.Contains(providers, named) {
		current, chosen = named, "requested"
	} else if selected, err := zcodeHostSelectedAccountProvider(rules, providers, client.hostData); err != nil {
		return nil, err
	} else if selected != "" {
		current, chosen = selected, "host-selected-plan"
	} else {
		current, chosen = providers[0], "provisioning-order"
	}
	base, err := zcodeBuiltinProviderRevision(catalogue)
	if err != nil {
		return nil, err
	}
	providerList := make([]any, len(providers))
	configurationProviders := map[string]any{}
	states := map[string]any{}
	for index, provider := range providers {
		providerList[index] = provider
		configurationProviders[provider] = map[string]any{"access": map[string]any{
			"type": zcodeAccountAccessType, "entitled": true}}
		states[provider] = map[string]any{
			"availability": "available", "entitled": true, "current": provider == current}
	}
	return map[string]any{
		"based_on":       base,
		"providers":      providerList,
		"current":        current,
		"current_source": chosen,
		"configuration": map[string]any{
			"revision":                    "account-config:" + base + ":" + strings.Join(providers, ","),
			"basedOnZCodeBuiltinRevision": base,
			"providers":                   configurationProviders,
			"states":                      states,
		},
	}, credentialFailure
}

// zcodeDeliverAccountProviders hands the host's account provider configuration
// to the app-server (deliver_account_providers).
//
// Only a pinned catalogue is accepted: without it the launcher does not own
// the path whose hash is the revision, and a delivery whose
// basedOnZCodeBuiltinRevision is even slightly off is silently ignored by the
// agent rather than refused. The answer is read back and recorded, because a
// launcher that cannot fill the registry has to be visible as that and not as
// a missing model later on.
func zcodeDeliverAccountProviders(client *zcodeClient, catalogue string, wanted map[string]any, directory string) error {
	delivered, credentialFailure := zcodeAccountProviderConfiguration(catalogue, wanted, client)
	if credentialFailure != nil && !errors.Is(credentialFailure, errZcodeCredentialUnavailable) {
		return credentialFailure
	}
	if delivered == nil {
		return credentialFailure
	}
	configuration, _ := jsondoc.Get(delivered, "configuration").(map[string]any)
	reply, err := client.request(zcodeAccountConfigMethod, configuration)
	if err != nil {
		return err
	}
	replyObject, isObject := reply.(map[string]any)
	var status any
	var count any
	if isObject {
		status = jsondoc.Get(replyObject, "status")
		count = jsondoc.Get(replyObject, "providerCount")
	}
	statusText, _ := status.(string)
	if (statusText != "received" && statusText != "unchanged") ||
		!jsondoc.ValuesEqual(count, len(jsondoc.List(jsondoc.Get(delivered, "providers")))) {
		embedded, err := jsondoc.CanonicalJSON(reply)
		if err != nil {
			return err
		}
		return &blockedError{message: "ZCODE_ACCOUNT_CONFIG: the host did not accept the account " +
			"provider configuration: " + string(embedded)}
	}
	if err := writeAtomicJSON(filepath.Join(directory, "account-provider.json"), map[string]any{
		"catalogue":      catalogue,
		"based_on":       jsondoc.Get(delivered, "based_on"),
		"providers":      jsondoc.Get(delivered, "providers"),
		"current":        jsondoc.Get(delivered, "current"),
		"current_source": jsondoc.Get(delivered, "current_source"),
		"status":         status,
		"provider_count": count,
		"source":         "host credential index",
	}); err != nil {
		return err
	}
	return credentialFailure
}

// --- applying the selection ---------------------------------------------------

// selectionSnapshot combines the session response with its reported updates.
func (z *zcodeClient) selectionSnapshot(snapshot any) nativeSelectionSnapshot {
	settings := maps.Clone(jsondoc.Object(jsondoc.Get(snapshot, "settings")))
	model := maps.Clone(jsondoc.Object(settings["model"]))
	maps.Copy(settings, z.settings)
	updatedModel := maps.Clone(jsondoc.Object(settings["model"]))
	// session/read and state.updated expose only the selected model. Keep
	// session/create's complete catalogue while the default arrives.
	if available, reported := model["available"]; reported {
		updatedModel["available"] = available
	}
	settings["model"] = updatedModel
	jsondoc.Object(snapshot)["settings"] = settings
	_, currentReported := updatedModel["current"]
	_, availableReported := updatedModel["available"]
	return nativeSelectionSnapshot{current: nativeSelectionString(zcodeSelection(snapshot)["model"]), currentReported: currentReported,
		available: zcodeAdvertisedModels(snapshot), availableReported: availableReported}
}

// awaitSelection reads omitted settings and receives session updates until ready.
func (z *zcodeClient) awaitSelection(snapshot any) error {
	read := false
	return awaitNativeSession("", z.client.hooks.defaultTimeoutOr(), func() nativeSelectionSnapshot {
		return z.selectionSnapshot(snapshot)
	}, func(wait *time.Duration) (bool, error) {
		if !read {
			read = true
			readback, err := z.client.request("session/read", map[string]any{"sessionId": z.identity}, *wait)
			if err != nil {
				return false, err
			}
			if !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(readback, "session"), "sessionId"), z.identity) {
				return false, &blockedError{message: "ZCODE_BINDING: missing or changed identity"}
			}
			if z.settings == nil {
				z.settings = map[string]any{}
			}
			maps.Copy(z.settings, jsondoc.Object(jsondoc.Get(readback, "settings")))
			return true, nil
		}
		message, err := z.client.receive(wait)
		params := jsondoc.Get(message, "params")
		return jsondoc.Get(message, "method") == "state.updated" && jsondoc.Get(params, "scope") == "session" &&
			jsondoc.Get(params, "sessionId") == z.identity, err
	})
}

// applySelection applies the bound selection and reads the host back; never
// substitutes. A host may silently ignore a setting it does
// not support (an unavailable thought level is dropped with a warning), so
// every value is confirmed from the host's own report before it is recorded.
// Nothing is persisted to the workspace's last-used selection.
//
// The established session supplies the advertised model list.
func (z *zcodeClient) applySelection(snapshot any, wanted map[string]any, effort string) (map[string]any, error) {
	configured := zcodeSelection(snapshot)
	if wanted != nil {
		wantedJSON, err := jsondoc.CanonicalJSON(wanted)
		if err != nil {
			return nil, err
		}
		wantedText := string(wantedJSON)
		if _, err := nativeSelectionReady(z.selectionSnapshot(snapshot), wantedText); err != nil {
			return nil, &blockedError{message: "ZCODE_CONFIG: requested exact provider/model is not advertised; no fallback"}
		}
		if jsondoc.Text(configured["model"]) != wantedText {
			changed, err := z.request("session/setModel", map[string]any{
				"sessionId":                  z.identity,
				"model":                      zcodeBoundModel(snapshot, wanted, effort),
				"persistAsWorkspaceLastUsed": false,
			})
			if err != nil {
				return nil, err
			}
			// The readback the host confirms with: a settings block with
			// entries. An absent or empty one keeps the snapshot's selection.
			if settings, isObject := jsondoc.Get(changed, "settings").(map[string]any); isObject && len(settings) > 0 {
				configured = zcodeSelection(changed)
			}
			if jsondoc.Text(configured["model"]) != wantedText {
				return nil, &blockedError{message: "ZCODE_CONFIG: requested selection was not applied"}
			}
		}
	} else if configured["model"] == "" {
		return nil, &blockedError{message: "ZCODE_CONFIG: native selected model missing"}
	}
	if effort != "" && !jsondoc.ValuesEqual(configured["reasoning_effort"], effort) {
		changed, err := z.request("session/setThoughtLevel", map[string]any{
			"sessionId":                  z.identity,
			"thoughtLevel":               effort,
			"persistAsWorkspaceLastUsed": false,
		})
		if err != nil {
			return nil, err
		}
		// The readback the host confirms with: a settings block with entries.
		if settings, isObject := jsondoc.Get(changed, "settings").(map[string]any); isObject && len(settings) > 0 {
			configured = zcodeSelection(changed)
		}
		if !jsondoc.ValuesEqual(configured["reasoning_effort"], effort) {
			return nil, &blockedError{message: "ZCODE_CONFIG: reasoning setting was not applied"}
		}
	}
	return configured, nil
}

// zcodeHandshake checks the agreed protocol and renders an incompatible
// protocol body as canonical JSON.
func zcodeHandshake(snapshot any) (map[string]any, error) {
	protocol := jsondoc.Object(jsondoc.Get(snapshot, "protocol"))
	if !jsondoc.ValuesEqual(protocol["name"], zcodeProtocolName) || !jsondoc.ValuesEqual(protocol["version"], zcodeProtocolVersion) {
		embedded, err := jsondoc.CanonicalJSON(protocol)
		if err != nil {
			return nil, err
		}
		return nil, &blockedError{message: fmt.Sprintf(
			"ZCODE_PROTOCOL: the app-server does not speak %s v%d: %s",
			zcodeProtocolName, zcodeProtocolVersion, string(embedded))}
	}
	return protocol, nil
}

// --- evidence materialization and reconciliation ------------------------------

// zcodeInputRequest selects the requests that open the turns of zcodeTurnJournal.
func zcodeInputRequest(frame map[string]any) bool {
	return frame["method"] == "session/send"
}

// zcodeTurnEvidence projects the same native frames during execution and
// recovery. The send acknowledgement binds session-level state changes to this
// input without inventing a turn ID. A later prompt boundary ends that binding.
type zcodeTurnEvidence struct {
	identity     any
	inputID      any
	previousTurn string
	content      string
	ack          any
	turn         any
	end          map[string]any
	released     bool
	seq          int64
	revision     int64
	promptActive bool
}

func newZcodeTurnEvidence(identity, inputID, acknowledgement any) *zcodeTurnEvidence {
	turn := &zcodeTurnEvidence{identity: identity, inputID: inputID, turn: "", seq: -1, revision: -1}
	turn.accept(acknowledgement)
	return turn
}

func (t *zcodeTurnEvidence) accept(acknowledgement any) {
	if jsondoc.Get(acknowledgement, "accepted") != true || !jsondoc.ValuesEqual(jsondoc.Get(acknowledgement, "sessionId"), t.identity) {
		return
	}
	t.ack = acknowledgement
	if revision, ok := zcodeRevision(jsondoc.Get(acknowledgement, "stateRevision")); ok {
		t.revision = revision
		t.promptActive = t.end == nil
	}
}

func zcodeRevision(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok || !isIntegerLiteral(number) {
		return 0, false
	}
	revision, err := number.Int64()
	return revision, err == nil && revision >= 0
}

func (t *zcodeTurnEvidence) observe(event map[string]any) error {
	if jsondoc.Get(event, "scope") == "session" {
		revision, ok := zcodeRevision(jsondoc.Get(event, "revision"))
		if t.revision < 0 || !ok || revision <= t.revision {
			return nil
		}
		t.revision = revision
		reason := jsondoc.Get(event, "reason")
		if t.end != nil && (reason == "prompt_failed" || reason == "prompt_completed") {
			t.released = true
			return nil
		}
		if !t.promptActive {
			return nil
		}
		switch reason {
		case "prompt_failed":
			return &blockedError{message: fmt.Sprintf("ZCODE_EXECUTION: prompt_failed for input %s in session %s at revision %d; host supplied no error detail", jsondoc.Text(t.inputID), jsondoc.Text(t.identity), revision), host: true}
		case "prompt_started", "prompt_completed":
			t.promptActive = false
		}
		return nil
	}
	value, ok := zcodeRevision(jsondoc.Get(event, "seq"))
	if !ok {
		return &blockedError{message: "ZCODE_BINDING: invalid sequence"}
	}
	if value <= t.seq {
		return nil
	}
	t.seq = value
	payload := jsondoc.Object(jsondoc.Get(event, "payload"))
	if !jsondoc.ValuesEqual(jsondoc.Get(payload, "inputId"), t.inputID) {
		return nil
	}
	eventType, err := mustEntry(event, "type")
	if err != nil {
		return err
	}
	if eventType == "turn.started" {
		id := nativeSelectionString(jsondoc.Get(event, "turnId"))
		if t.turn != "" || id == "" {
			return &blockedError{message: "ZCODE_BINDING: duplicate/missing start"}
		}
		if id == t.previousTurn {
			return &blockedError{message: "ZCODE_BINDING: continuation returned its previous turn"}
		}
		t.turn = id
	}
	if eventType == "turn.failed" || eventType == "turn.completed" {
		if t.turn == "" || !jsondoc.ValuesEqual(t.turn, jsondoc.Get(event, "turnId")) || t.end != nil {
			return &blockedError{message: "ZCODE_BINDING: terminal mismatch"}
		}
		t.promptActive = false
		t.end = event
	}
	return nil
}

func (t *zcodeTurnEvidence) terminalError() error {
	payload := jsondoc.Object(jsondoc.Get(t.end, "payload"))
	if jsondoc.Get(t.end, "type") == "turn.completed" && jsondoc.Get(payload, "resultType") == "success" {
		return nil
	}
	if malformed := nativeModelOutputFailure("ZCODE", payload); malformed != nil {
		return malformed
	}
	return &blockedError{message: "ZCODE_EXECUTION: turn failed: " + jsondoc.Text(payload)}
}

func zcodeUsageSource(directory, identity string, request any) (string, error) {
	turns, err := zcodeIssuedTurnJournal(directory, identity, request)
	if err != nil {
		return "", err
	}
	return zcodeWriteUsage(directory, turns)
}

func zcodeWriteUsage(directory string, turns []*zcodeTurnEvidence) (string, error) {
	// This decoder input is a projection of the journal, which remains the
	// original evidence. Rebuilding a projection cannot change a receipt.
	lines := make([][]byte, 0, len(turns))
	for _, turn := range turns {
		if turn.end == nil || turn.ack == nil {
			return "", &blockedError{message: "ZCODE_RESULT: matching native usage terminal is missing"}
		}
		body, err := jsondoc.CanonicalBody(turn.end)
		if err != nil {
			return "", err
		}
		lines = append(lines, body)
	}
	path := filepath.Join(directory, "native-usage.jsonl")
	return path, atomicfile.Publish(path, bytes.Join(lines, []byte{'\n'}), 0600, false)
}

func zcodeObserve(directory string, services ExecutionServices) (map[string]any, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	selection, err := mustEntry(binding, "selection")
	if err != nil {
		return nil, err
	}
	turns, err := zcodeTurnJournal(directory, binding)
	if err != nil {
		return nil, err
	}
	turn := turns[len(turns)-1]
	if turn.end == nil {
		return nil, &blockedError{message: "ZCODE_RESULT: matching native completion is missing"}
	}
	if err := turn.terminalError(); err != nil {
		return nil, err
	}
	endPayload := jsondoc.Object(jsondoc.Get(turn.end, "payload"))
	scope, err := zcodeSemanticTurn(directory, turn)
	if err != nil {
		return nil, err
	}
	submission, err := writeSubmittedAnswer(directory, scope, services)
	if err != nil {
		return nil, err
	}
	transcript, err := zcodeWriteUsage(directory, turns)
	if err != nil {
		return nil, err
	}
	return submission.evidenceSource(directory, "zcode", turn.identity, map[string]any{
		"native_turn":    turn.turn,
		"input_id":       turn.inputID,
		"selection":      selection,
		"transcript":     transcript,
		"usage_evidence": jsondoc.Get(endPayload, "usage"),
	}, services)
}

func zcodeContinuationBinding(request any) (map[string]any, error) {
	handle := jsondoc.Get(request, "continuation")
	if handle == nil {
		return nil, nil
	}
	value := jsondoc.Object(jsondoc.Get(handle, "payload"))
	selection := value["selection"]
	_, effortReported := jsondoc.Get(selection, "reasoning_effort").(string)
	mode := nativeSelectionString(value["permissionMode"])
	if jsondoc.Get(jsondoc.Get(request, "engine"), "execution") == nil || nativeSelectionString(jsondoc.Get(request, "sourceResult")) == "" ||
		jsondoc.Get(handle, "provider") != host.ZCode || nativeSelectionString(value["sessionId"]) == "" ||
		nativeSelectionString(value["inputId"]) == "" || nativeSelectionString(value["turnId"]) == "" ||
		!filepath.IsAbs(nativeSelectionString(value["workspace"])) || nativeSelectionString(jsondoc.Get(selection, "model")) == "" ||
		!effortReported || mode != "" && !slices.Contains(zcodePermissionModes, mode) {
		return nil, &blockedError{message: "ZCODE_BINDING: continuation requires its issued original session, input, turn, workspace and configuration"}
	}
	return value, nil
}

func zcodeContinuationEvidence(directory, identity string) (workflow.NativeHandle, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	turn, err := zcodeObservedTurn(directory, binding)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	start, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	selection := jsondoc.Get(start, "selection")
	ack := turn.ack
	workspace := nativeSelectionString(jsondoc.Get(start, "workspace"))
	acknowledgement := jsondoc.Get(start, "acknowledgement")
	nativeWorkspace := zcodeAcknowledgedWorkspace(acknowledgement)
	if err := zcodeVerifyStart(nil, acknowledgement, identity); err != nil {
		return workflow.NativeHandle{}, err
	}
	if turn.end == nil || turn.identity != identity || jsondoc.Get(start, "identity") != identity || jsondoc.Get(ack, "accepted") != true ||
		jsondoc.Get(ack, "sessionId") != identity || !jsondoc.ValuesEqual(jsondoc.Get(binding, "selection"), selection) ||
		!filepath.IsAbs(nativeWorkspace) || resolveNativePath(nativeWorkspace) != workspace {
		return workflow.NativeHandle{}, &blockedError{message: "ZCODE_BINDING: continuation differs from the original acknowledged turn and configuration"}
	}
	if err := turn.terminalError(); err != nil {
		return workflow.NativeHandle{}, err
	}
	body, err := json.Marshal(map[string]any{
		"sessionId": identity, "inputId": turn.inputID, "turnId": turn.turn,
		"workspace": workspace, "selection": selection, "permissionMode": jsondoc.Get(binding, "permission_mode"),
	})
	return workflow.NativeHandle{Provider: host.ZCode, Payload: body}, err
}

// --- the execute sequence -----------------------------------------------------

// zcodeExecute runs ZCode's app-server sequence for one request
// : parse the request, establish the session, prepare
// the turn, send it, wait it out, settle the evidence.
func zcodeExecute(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	directory = resolveNativePath(directory)
	req, err := zcodeParseRequest(request, directory)
	if err != nil {
		return nil, err
	}
	session, err := zcodeOpenSession(req, directory, probe)
	if err != nil {
		return nil, err
	}
	defer session.close()
	if probe {
		result, err := session.probeResult(req.binding)
		if err == nil && jsondoc.Get(request, "selection_options") == true {
			result["selection_options"] = zcodeSelectionOptions(session.snapshot)
		}
		return result, err
	}
	if err := session.prepareTurn(req); err != nil {
		return nil, err
	}
	if err := session.runTurn(request, services); err != nil {
		return nil, err
	}
	if _, err := session.client.request("session/close", map[string]any{"sessionId": session.identity}); err != nil {
		return nil, err
	}
	session.attached = false
	return nil, nil
}

func zcodeSelectionOptions(snapshot any) host.SelectionCatalogue {
	current := nativeModelSelection(zcodeSelection(snapshot))
	catalogue := host.SelectionCatalogue{Current: current, Default: current, Source: "ZCode session settings"}
	permission := host.SelectionOption{ID: "permission_mode", Label: "原生审批模式", Kind: "select"}
	for _, mode := range zcodePermissionModes {
		permission.Choices = append(permission.Choices, host.SelectionOptionValue{Value: mode, Label: mode})
	}
	catalogue.Options = append(catalogue.Options, permission)
	for _, entry := range jsondoc.List(jsondoc.Get(jsondoc.Get(jsondoc.Get(snapshot, "settings"), "model"), "available")) {
		ref, ok := jsondoc.Get(entry, "ref").(map[string]any)
		if !ok {
			continue
		}
		encoded, err := jsondoc.CanonicalJSON(ref)
		if err != nil {
			continue
		}
		option := host.ModelOption{Value: string(encoded), Label: nativeSelectionString(jsondoc.Get(entry, "name"))}
		if option.Label == "" {
			option.Label = nativeSelectionString(jsondoc.Get(entry, "label"))
		}

		reasoning := zcodeAdvertisedReasoning(snapshot, ref)
		option.Efforts = jsondoc.Strings(jsondoc.Get(reasoning, "levels"), "")
		option.DefaultEffort = nativeSelectionString(jsondoc.Get(reasoning, "default"))

		catalogue.Models = append(catalogue.Models, option)
	}
	return catalogue
}

// zcodeRequest is one execution's parsed request: the shared dispatch plus
// ZCode's own fields — the wanted selection, the
// reasoning effort, and the permission mode a session is
// switched to. The prompt and schema stay unparsed until sendTurn: their
// absence surfaces only there, after the session evidence exists.
type zcodeRequest struct {
	*nativeDispatch
	continuation     map[string]any
	wanted           map[string]any
	effort           string
	wantedMode       string
	selectionOptions bool
}

// zcodeParseRequest resolves the request's shared dispatch, then its own
// fields, in the order the sequence reads them.
func zcodeParseRequest(request any, directory string) (zcodeRequest, error) {
	dispatch, err := newNativeDispatch(request, directory, zcodePaths.capture)
	if err != nil {
		return zcodeRequest{}, err
	}
	req := zcodeRequest{nativeDispatch: dispatch, selectionOptions: jsondoc.Get(request, "selection_options") == true}
	modelValue, _ := jsondoc.GetOr(request, "model", "").(string)
	req.wanted, err = zcodeReference(modelValue)
	if err != nil {
		return zcodeRequest{}, err
	}
	req.effort, _ = jsondoc.GetOr(request, "reasoning_effort", "").(string)
	// Approval mode is independent of the issued workspace/tool admission.
	req.wantedMode = requestOption(request, "permission_mode")
	req.continuation, err = zcodeContinuationBinding(request)
	if err != nil {
		return zcodeRequest{}, err
	}
	if req.continuation != nil {
		workspace := nativeSelectionString(req.continuation["workspace"])
		selection := req.continuation["selection"]
		model, err := zcodeReference(nativeSelectionString(jsondoc.Get(selection, "model")))
		if err != nil {
			return zcodeRequest{}, err
		}
		effort, _ := jsondoc.Get(selection, "reasoning_effort").(string)
		if resolveNativePath(workspace) != req.workspace ||
			req.wanted != nil && !jsondoc.ValuesEqual(req.wanted, model) ||
			req.effort != "" && req.effort != effort {
			return zcodeRequest{}, &blockedError{message: "ZCODE_BINDING: continuation differs from the original workspace or model selection"}
		}
		req.wanted, req.effort = model, effort
		if req.wantedMode == "" {
			req.wantedMode = nativeSelectionString(req.continuation["permissionMode"])
		}
	}
	return req, nil
}

// zcodeSession is one execution's established app-server session: the
// connected client plus the identity, handshake protocol, creation snapshot
// and confirmed selection the turn steps consume. attached tracks the
// session's own lifetime: close() ends an attached session on the host
// before the transport closes.
type zcodeSession struct {
	client               *zcodeClient
	directory            string
	inputID              string
	identity             string
	snapshot             any
	protocol             map[string]any
	configured           map[string]any
	attached             bool
	independentPlanState bool
	turn                 *zcodeTurnEvidence
}

// close is the deferred cleanup of every zcodeExecute path.
func (s *zcodeSession) close() {
	if s.attached {
		closeNativeSession(s.client.client, s.identity)
	}
	s.client.client.close()
}

// zcodeOpenSession launches the app-server and establishes the session the
// request names: the account provider overlay a launcher-started app-server
// cannot start without, the create-or-resume call, the handshake, the
// identity binding, the selection application and the read-only tool policy.
// On failure the client this function launched is closed here — zcodeExecute
// owns the cleanup only of a session it was handed.
func zcodeOpenSession(req zcodeRequest, directory string, probe bool) (*zcodeSession, error) {
	location := map[string]any{"workspacePath": req.workspace, "workspaceKey": req.workspace}
	params := map[string]any{"workspace": location}
	method := "session/create"
	if req.continuation == nil {
		params["persistence"] = "immediate"
	} else {
		method = "session/resume"
		params["sessionId"] = req.continuation["sessionId"]
		if probe || req.selectionOptions {
			return nil, &blockedError{message: "ZCODE_BINDING: continuation is an issued execution"}
		}
	}
	if !probe {
		server, err := nativeToolServer(directory)
		if err != nil {
			return nil, err
		}
		params["mcpServers"] = []any{server}
		if !nativeCommands(req.request) {
			tools := zcodeManagedTools
			if signedGrant(req.request).ControllerCommands() && jsondoc.Get(req.request, "nativeCommands") == true {
				tools = append(slices.Clone(tools), taskToolPrefix+nativeCommandTool)
			}
			params["toolAllowlist"] = tools
		}
	}
	if probe {
		params["titleGenerationEnabled"] = false
	}
	launch, err := mustEntry(req.binding, "launch")
	if err != nil {
		return nil, err
	}
	client, err := newZcodeClient(jsondoc.Object(launch), req.workspace, directory, zcodeLaunchEnvironment(req.binding))
	if err != nil {
		return nil, err
	}
	s := &zcodeSession{client: client, directory: directory}
	established := false
	defer func() {
		if !established {
			s.close()
		}
	}()
	// The protocol serves requests after native provider bootstrap has settled
	// the active catalogue. Cross that boundary before reading its revision;
	// the account overlay must then precede the session's selection snapshot.
	catalogue := zcodePinnedCatalogue(req.binding)
	client.signsIn = catalogue != ""
	if catalogue != "" || !probe && (!req.readOnly || req.wantedMode != "") {
		capabilities, err := client.request("runtime/capabilities", map[string]any{})
		if err != nil && (catalogue != "" || !client.capabilitiesUnsupported) {
			return nil, err
		}
		s.independentPlanState = jsondoc.Get(capabilities, "independentPlanState") == true
	}
	var credentialFailure error
	if catalogue != "" {
		if !filepath.IsAbs(catalogue) {
			catalogue = filepath.Join(req.workspace, catalogue)
		}
		credentialFailure = zcodeDeliverAccountProviders(client, catalogue, req.wanted, directory)
		if credentialFailure != nil && (req.wanted != nil || !errors.Is(credentialFailure, errZcodeCredentialUnavailable)) {
			return nil, credentialFailure
		}
	}
	snapshot, err := client.request(method, params)
	if err != nil {
		return nil, err
	}
	s.snapshot = snapshot
	protocol, err := zcodeHandshake(snapshot)
	if err != nil {
		return nil, err
	}
	s.protocol = protocol
	sessionIdentity, _ := jsondoc.GetOr(jsondoc.Object(jsondoc.Get(snapshot, "session")), "sessionId", "").(string)
	if sessionIdentity == "" || req.continuation != nil && sessionIdentity != req.continuation["sessionId"] {
		return nil, &blockedError{message: "ZCODE_BINDING: missing or changed identity"}
	}
	s.identity = sessionIdentity
	client.identity = s.identity
	s.attached = true
	if err := zcodeVerifyContinuationStart(req.continuation, snapshot, s.identity); err != nil {
		return nil, err
	}
	if err := client.awaitSelection(snapshot); err != nil {
		if errors.Is(err, errNativeModelUnavailable) && catalogue != "" {
			return nil, cmp.Or(credentialFailure, error(errZcodeNeverSignedIn))
		}
		return nil, err
	}
	s.configured = zcodeSelection(snapshot)
	if !req.selectionOptions {
		configured, err := client.applySelection(snapshot, req.wanted, req.effort)
		if err != nil {
			return nil, err
		}
		if req.continuation != nil && !jsondoc.ValuesEqual(req.continuation["selection"], configured) {
			return nil, &blockedError{message: "ZCODE_CONFIG: resumed session differs from the original model and reasoning"}
		}
		s.configured = configured
	}
	if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{
		"identity": s.identity, "provider": "zcode", "workspace": req.workspace, "selection": s.configured,
		"acknowledgement": map[string]any{"protocol": s.protocol, "session": jsondoc.Get(snapshot, "session")},
	}); err != nil {
		return nil, err
	}
	if req.readOnly {
		if err := writeAtomicJSON(filepath.Join(directory, "tool-policy.json"), map[string]any{
			"read_only": true,
			"allowed":   zcodeManagedTools,
		}); err != nil {
			return nil, err
		}
	}
	established = true
	return s, nil
}

// probeResult closes the fresh session and reports the probe answer: the
// handshake protocol, the confirmed selection, the binding and the two
// interaction facts a probe can verify.
func (s *zcodeSession) probeResult(binding map[string]any) (map[string]any, error) {
	if _, err := s.client.request("session/close", map[string]any{"sessionId": s.identity}); err != nil {
		return nil, err
	}
	s.attached = false
	interactions, err := nativeInteractionStatus(s.client.client.directory)
	if err != nil {
		return nil, err
	}
	mcpAuth := "not_verified"
	for _, interaction := range interactions {
		if jsondoc.Text(jsondoc.Get(jsondoc.Object(interaction), "status")) == "official_auth_unavailable" {
			mcpAuth = "unavailable"
			break
		}
	}
	return map[string]any{
		"provider":     "zcode",
		"protocol":     s.protocol,
		"selection":    s.configured,
		"binding":      binding,
		"model_calls":  0,
		"interactions": interactions,
		"native_tools": "not_verified",
		"mcp_auth":     mcpAuth,
	}, nil
}

// prepareTurn settles the turn's fixed preconditions: the event-stream
// subscription, the permission mode and tool policy of a non-read-only
// session, and the native source binding the turn's evidence is matched by.
func (s *zcodeSession) prepareTurn(req zcodeRequest) error {
	subscribed, err := s.client.request("session/subscribe", map[string]any{
		"sessionId":       s.identity,
		"deliveryKind":    "desktop-continuous",
		"includeSnapshot": false,
	})
	if err != nil {
		return err
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(subscribed, "sessionId"), s.identity) {
		return &blockedError{message: "ZCODE_BINDING: subscription identity differs"}
	}
	permissionMode := ""
	if !req.readOnly || req.wantedMode != "" {
		permissionMode, err = s.readPermissionMode(req.workspace, req.wantedMode)
		if err != nil {
			return err
		}
	}
	if !req.readOnly {
		if err := writeAtomicJSON(filepath.Join(s.directory, "tool-policy.json"), map[string]any{
			"read_only":       false,
			"permission_mode": permissionMode,
		}); err != nil {
			return err
		}
	}
	s.inputID = "formal-gates-" + filepath.Base(s.directory)
	turnBinding := map[string]any{"sessionId": s.identity, "inputId": s.inputID, "selection": s.configured}
	if req.continuation != nil {
		if req.continuation["inputId"] == s.inputID {
			return &blockedError{message: "ZCODE_BINDING: continuation requires a new input"}
		}
		turnBinding["previousTurn"] = req.continuation["turnId"]
	}
	if !req.readOnly || req.wantedMode != "" {
		turnBinding["permission_mode"] = permissionMode
	}
	return writeAtomicJSON(filepath.Join(s.directory, "native-source.json"), turnBinding)
}

func (s *zcodeSession) readPermissionMode(workspace, wanted string) (string, error) {
	readback := s.snapshot
	if wanted != "" {
		var err error
		readback, err = s.client.request("session/setMode", map[string]any{"sessionId": s.identity, "mode": wanted})
		if err != nil {
			return "", err
		}
	}
	mode, _ := jsondoc.Get(jsondoc.Get(jsondoc.Get(readback, "settings"), "mode"), "current").(string)
	if s.independentPlanState {
		var err error
		mode, err = s.readIndependentPermission(workspace)
		if err != nil {
			return "", err
		}
	}
	if wanted != "" && mode != wanted {
		return "", &blockedError{message: "ZCODE_CONFIG: permission mode was not applied"}
	}
	return mode, nil
}

// An independent Plan state is projected only by the V4 configuration. Read
// its initial snapshot on the existing client before sending the first input.
func (s *zcodeSession) readIndependentPermission(workspace string) (mode string, resultErr error) {
	topic := "conversation/" + s.identity
	owner := map[string]any{"topic": topic, "connectionId": "formal-gates"}
	request := maps.Clone(owner)
	request["clientMode"] = "desktop-continuous"
	request["workspace"] = map[string]any{"workspacePath": workspace, "workspaceKey": workspace}
	reply, err := s.client.request("v4/conversation/subscribe", request)
	if err != nil {
		return "", err
	}
	badProof := &blockedError{message: "ZCODE_CONFIG: original independent permission state is unavailable"}
	ack := jsondoc.Get(reply, "ack")
	subscription, _ := jsondoc.Get(ack, "subscriptionId").(string)
	epoch, _ := jsondoc.Get(ack, "logEpoch").(string)
	if subscription == "" || epoch == "" || jsondoc.Get(ack, "mode") != "snapshot" {
		return "", badProof
	}
	owner["subscriptionId"] = subscription
	defer func() {
		_, err := s.client.request("v4/conversation/unsubscribe", owner)
		if resultErr == nil {
			resultErr = err
		}
	}()
	client := s.client.client
	budget := client.hooks.defaultTimeoutOr()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		notification, err := client.receive(nativeWaitDuration(budget, deadline, true))
		if errors.Is(err, errNativeTimedOut) {
			break
		}
		if err != nil {
			return "", err
		}
		if jsondoc.Get(notification, "method") != "v4/conversation/frame" {
			continue
		}
		wire := jsondoc.Get(notification, "params")
		frame := jsondoc.Get(wire, "frame")
		payload := jsondoc.Get(frame, "payload")
		snapshot := jsondoc.Get(payload, "snapshot")
		if jsondoc.Get(wire, "topic") != topic || jsondoc.Get(wire, "subscriptionId") != subscription ||
			!jsondoc.ValuesEqual(jsondoc.Get(wire, "wireVersion"), 3) ||
			jsondoc.Get(wire, "kind") != "complete" || jsondoc.Get(wire, "deliveryKind") != "initial" ||
			jsondoc.Get(frame, "topic") != topic || jsondoc.Get(frame, "subscriptionId") != subscription ||
			jsondoc.Get(payload, "kind") != "snapshot" || jsondoc.Get(snapshot, "sessionId") != s.identity || jsondoc.Get(snapshot, "logEpoch") != epoch {
			return "", badProof
		}
		config := jsondoc.Get(snapshot, "config")
		base, _ := jsondoc.Get(config, "mode").(string)
		plan, reported := jsondoc.Get(config, "planEnabled").(bool)
		if base == "" || base == "plan" || !reported {
			return "", badProof
		}
		if plan {
			return "plan", nil
		}
		return base, nil
	}
	return "", badProof
}

// sendTurn builds the prompt and sends it as this turn's input.
func (s *zcodeSession) sendTurn(request any) error {
	promptValue, err := mustEntry(request, "prompt")
	if err != nil {
		return err
	}
	prompt, ok := promptValue.(string)
	if !ok {
		return fmt.Errorf("prompt must be a string")
	}
	binding, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
	if err != nil {
		return err
	}
	return s.sendInput(prompt, nativeSelectionString(jsondoc.Get(binding, "previousTurn")))
}

func (s *zcodeSession) sendInput(prompt, previous string) error {
	ack, err := s.client.request("session/send", map[string]any{
		"sessionId": s.identity, "inputId": s.inputID, "content": prompt, "toolDenylist": zcodeSchedulingTools,
	})
	if err != nil {
		return err
	}
	s.turn = newZcodeTurnEvidence(s.identity, s.inputID, ack)
	if s.turn.ack == nil {
		return &blockedError{message: "ZCODE_BINDING: input not accepted"}
	}
	s.turn.previousTurn = previous
	binding, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
	if err != nil {
		return err
	}
	if jsondoc.Get(binding, "inputId") == s.inputID {
		jsondoc.Object(binding)["sendAcknowledgement"] = ack
		return writeAtomicJSON(filepath.Join(s.directory, "native-source.json"), binding)
	}
	return nil
}

func (s *zcodeSession) awaitTurn(onStart func() error) error {
	for s.turn.end == nil {
		if err := s.consumeTurnEvents(onStart); err != nil {
			return err
		}
		if s.turn.end == nil {
			if _, err := s.client.client.receive(nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *zcodeSession) consumeTurnEvents(onStart func() error) error {
	for index, event := range s.client.events {
		s.client.events[index] = nil
		if !jsondoc.ValuesEqual(jsondoc.Get(event, "sessionId"), s.identity) {
			return &blockedError{message: "ZCODE_BINDING: event from another session"}
		}
		started := s.turn.turn != ""
		if err := s.turn.observe(event); err != nil {
			return err
		}
		if !started && s.turn.turn != "" && onStart != nil {
			if err := onStart(); err != nil {
				return err
			}
		}
	}
	s.client.events = s.client.events[:0]
	return nil
}

// --- provider dispatch and the registry operations ------------------------------

// zcodeVerifyStart checks the original session acknowledgement and protocol.
func zcodeVerifyStart(request, acknowledgement any, identity string) error {
	if jsondoc.Get(jsondoc.Get(acknowledgement, "session"), "sessionId") != identity {
		return fmt.Errorf("native session acknowledgement differs")
	}
	if _, err := zcodeHandshake(acknowledgement); err != nil {
		return err
	}
	continuation, err := zcodeContinuationBinding(request)
	if err != nil {
		return err
	}
	return zcodeVerifyContinuationStart(continuation, acknowledgement, identity)
}

func zcodeVerifyContinuationStart(continuation map[string]any, acknowledgement any, identity string) error {
	if continuation == nil {
		return nil
	}
	workspace := zcodeAcknowledgedWorkspace(acknowledgement)
	if identity != continuation["sessionId"] || !filepath.IsAbs(workspace) || resolveNativePath(workspace) != resolveNativePath(jsondoc.Text(continuation["workspace"])) {
		return &blockedError{message: "ZCODE_BINDING: resumed session or workspace differs from its original"}
	}
	return nil
}

func zcodeAcknowledgedWorkspace(acknowledgement any) string {
	return nativeSelectionString(jsondoc.Get(jsondoc.Get(jsondoc.Get(acknowledgement, "session"), "workspace"), "workspacePath"))
}

func zcodeRootEvent(message, identity any) map[string]any {
	if identity == nil || identity == "" {
		return nil
	}
	event, ok := jsondoc.Get(message, "params").(map[string]any)
	if !ok || !jsondoc.ValuesEqual(event["sessionId"], identity) {
		return nil
	}
	switch jsondoc.Get(message, "method") {
	case "session/event":
		return event
	case "state.updated":
		if event["scope"] == "session" {
			return event
		}
	}
	return nil
}
