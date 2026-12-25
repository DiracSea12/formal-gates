// Package host owns platform descriptions and native evidence interpretation.
// It has no dependency on the engine, settings loader or execution transport.
package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
)

const (
	Claude    = "claude-code"
	Codex     = "codex"
	Cursor    = "cursor"
	DeepSeek  = "deepseek-harness"
	ZCode     = "zcode"
	WorkBuddy = "workbuddy"
	Devin     = "devin"
	Default   = "default"
)

type HookKind string

const (
	HookNested HookKind = "nested"
	HookFlat   HookKind = "flat"
	HookZCode  HookKind = "zcode"
	HookDSH    HookKind = "dsh"
)

type HookProtocol string

const (
	ProtocolGeneric HookProtocol = "generic"
	ProtocolCodex   HookProtocol = "codex"
	ProtocolZCode   HookProtocol = "zcode"
)

// ConfirmationChannel records the source of an accepted confirmation.
type ConfirmationChannel string

const (
	// ConfirmationConversation records startup consuming the user's recorded
	// intake route and configuration selection.
	ConfirmationConversation ConfirmationChannel = "conversation"
	// ConfirmationElicitation sends a confirmation-only form for the original
	// operation. The host's permission policy decides whether to prompt or
	// accept without interaction. It is the zero-value default.
	ConfirmationElicitation ConfirmationChannel = ""
	// ConfirmationHostPermission treats the host's tool-call permission gate
	// as the approval authority: the host decides before the call reaches the
	// service, so an arrived call is already confirmed by that gate.
	ConfirmationHostPermission ConfirmationChannel = "host-permission"
	// ConfirmationAdoptedFindings records a revision that only carries out
	// findings the user already adopted.
	ConfirmationAdoptedFindings ConfirmationChannel = "adopted-findings"
)

type PathLayout struct {
	GlobalBase        string
	GlobalHookConfig  string
	GlobalManaged     string
	ProjectBase       string
	ProjectHookConfig string
	ProjectManaged    string
}

type HookSpec struct {
	Kind        HookKind
	Protocol    HookProtocol
	GateEvent   string
	GateMatcher string
	GateTimeout bool
	// TurnEndEvent names the event the host raises before its main conversation
	// ends a turn, when ContinueTurn's reply keeps that turn going. A host whose
	// event is not verified declares none.
	TurnEndEvent string
	// LimitsTurnEnds marks a host that bounds by itself how often one turn is
	// kept going. Other hosts mark a turn that was, and it is kept going once.
	LimitsTurnEnds bool
	// BindProvider appends --provider <id> to the installed gate hook command.
	BindProvider bool
	// ProjectDirEnv names the environment variable holding the project
	// directory when the hook payload carries no cwd.
	ProjectDirEnv string
}

// Events lists the events that run the decision command.
func (hook HookSpec) Events() []string {
	if hook.TurnEndEvent == "" {
		return []string{hook.GateEvent}
	}
	return []string{hook.GateEvent, hook.TurnEndEvent}
}

type displayedMessageReader func(Call, string, string, func(string) bool) (string, error)

type Descriptor struct {
	SessionEnvironmentKey          string
	ReadCall                       func(CallMetadata, *CallSource) (Call, error)                `json:"-"`
	CallSource                     *CallSourcePolicy                                            `json:"-"`
	VerifyTool                     func(json.RawMessage, string, string, json.RawMessage) error `json:"-"`
	VerifyController               func(Call, string) (bool, error)                             `json:"-"`
	ReadDisplayedMessage           displayedMessageReader                                       `json:"-"`
	DirectConfirmationPresentation bool                                                         `json:"-"`
	DelegateNativeCommands         bool                                                         `json:"-"`
	CommandCell                    func(string, Call) (string, string, error)                   `json:"-"`
	DirectCommandTurn              func(Call) (string, error)                                   `json:"-"`
	// ConfirmationOutlet names where the model sends the confirmation body; a
	// host whose program displays the body declares none.
	ConfirmationOutlet string `json:"-"`
	// PagedFormClient is the MCP client name of a host that shows a form one
	// field per page, each accepting text beside its choices. A host that shows
	// all fields together, or whose display is not established, declares none.
	PagedFormClient string `json:"-"`
	// ParentEntry tells the original parent session of a run how to regain
	// native operation authority; nil when the host declares no such entry.
	ParentEntry func(root, runID string) string `json:"-"`
	// ReadControllerGrant reads, as the controlling host, the current
	// session's grant for the execution workspace (call, config root,
	// workspace); an undeclared reader supplies none.
	ReadControllerGrant func(Call, string, string) (Grant, error) `json:"-"`
	// LendsSandbox marks a host that lends its session sandbox only to MCP
	// tool calls (Call.Sandbox). A process the session starts through its
	// shell runs inside that sandbox without holding it.
	LendsSandbox bool `json:"-"`
	// ExecutorLevels lists by GOOS, narrowest first, the native settings the
	// platform applies and reads back as an independent runner.
	ExecutorLevels map[string][]ExecutorLevel `json:"-"`

	ReadExecutionUsage func(directory string, transcript []byte, sample func(string) ([]byte, error)) (Usage, error) `json:"-"`

	ReadUsage     func(io.Reader) (Usage, error) `json:"-"`
	Configuration []ConfigField
	ID            string
	InstallName   string
	ManifestName  string
	Aliases       []string
	Installable   bool
	Paths         PathLayout
	Hook          HookSpec
	// EnvironmentKeys are variables the host, or the formal-gates plugin running
	// inside it, sets for the processes it starts. User configuration such as a
	// config directory never identifies the calling host: it is commonly set
	// globally for every terminal.
	EnvironmentKeys []string `json:"-"`
	// ConfigurationKeys are user configuration variables the host reads, such as
	// its config directory. Runs isolated from the user clear them as well.
	ConfigurationKeys []string `json:"-"`
	LifecycleRequired bool
	// Confirmation selects the verified ordinary-operation permission contract.
	// Business form support alone is not permission-policy support. HostPermission
	// admits only the current exact tool call; later operations need their own
	// native execution or request-specific callback. Elicitation is used only
	// where the host applies its native permission policy to the empty form.
	Confirmation ConfirmationChannel
	// Children describes the host's program-callable native child agents;
	// nil when formal-gates cannot dispatch children to the host.
	Children *ChildWorkers `json:"-"`
	// ModelScopedSelection marks a native catalogue read that depends on the
	// requested model. Other platforms answer the same for every model.
	ModelScopedSelection bool `json:"-"`
}

var descriptors = []*Descriptor{
	{
		ID: Claude, ReadCall: readClaudeCall, VerifyTool: verifyClaudeTool, VerifyController: verifyClaudeController, ReadControllerGrant: readClaudeControllerGrant, ReadUsage: parseClaudeTranscript, EnvironmentKeys: []string{"CLAUDE_CODE_ENTRYPOINT"}, ConfigurationKeys: []string{"CLAUDE_CONFIG_DIR"},
		ReadDisplayedMessage:           readClaudeDisplayedMessage,
		DirectConfirmationPresentation: true,
		DelegateNativeCommands:         true,
		CallSource:                     &CallSourcePolicy{ResultChunkBytes: 4 * 1024 * 1024, Transcript: ClaudeTranscript},
		Configuration:                  []ConfigField{ExecutableConfig("claudeExecutable", "claude"), StringConfig("claudeHome", "")},
		InstallName:                    "claude",
		ManifestName:                   "Claude Code",
		Aliases:                        []string{"claude", "claude-code", "claude code"},
		Installable:                    true,
		Paths: PathLayout{
			GlobalBase: ".claude/skills", GlobalHookConfig: ".claude/settings.json", GlobalManaged: ".claude/CLAUDE.md",
			ProjectBase: ".claude/skills", ProjectHookConfig: ".claude/settings.json", ProjectManaged: "CLAUDE.md",
		},
		Hook:              HookSpec{Kind: HookNested, Protocol: ProtocolGeneric, GateEvent: "PreToolUse", GateMatcher: "*", BindProvider: true},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,
		Children: &ChildWorkers{
			Observe:          Invocation.observeClaude,
			ReportsWorkspace: true,
			ModelMatches:     ClaudeModelMatches,
		},
	},
	{
		ID: Codex, ReadCall: readCodexCall, VerifyController: verifyCodexController, ReadControllerGrant: readCodexControllerGrant, LendsSandbox: true, SessionEnvironmentKey: "CODEX_THREAD_ID", ReadUsage: parseCodexTranscript, EnvironmentKeys: []string{"CODEX_THREAD_ID"}, ConfigurationKeys: []string{"CODEX_HOME"},
		ReadDisplayedMessage:   readCodexDisplayedMessage,
		ConfirmationOutlet:     "使用 send_message_to_user_async",
		DelegateNativeCommands: true,
		CommandCell:            readCodexCommandCell,
		ParentEntry:            codexParentEntry,
		CallSource:             &CallSourcePolicy{Transport: CodexCodeModeTransport, DeferredControl: true},
		Configuration:          []ConfigField{ExecutableConfig("codexExecutable", ""), StringConfig("codexHome", "")},
		InstallName:            "codex",
		ManifestName:           "Codex",
		Aliases:                []string{"codex"},
		Installable:            true,
		Paths: PathLayout{
			GlobalBase: ".codex/skills", GlobalHookConfig: ".codex/hooks.json", GlobalManaged: ".codex/AGENTS.md",
			ProjectBase: ".codex/skills", ProjectHookConfig: ".codex/hooks.json", ProjectManaged: "AGENTS.md",
		},
		Hook:              HookSpec{Kind: HookNested, Protocol: ProtocolCodex, GateEvent: "PreToolUse", GateMatcher: ".*", GateTimeout: true, TurnEndEvent: "Stop", BindProvider: true},
		LifecycleRequired: true,
		Children: &ChildWorkers{
			Observe:           Invocation.observeCodex,
			StopTargetActive:  Invocation.codexStopTargetActive,
			StopRetryTarget:   Invocation.codexStopRetryTarget,
			UsageInHostRecord: true,
			ReportsEffort:     true,
		},
	},
	{
		ID: Cursor, EnvironmentKeys: []string{"CURSOR_TRACE_ID", "CURSOR_RUNTIME"},
		DelegateNativeCommands: true,
		Configuration:          []ConfigField{ExecutableConfig("cursorExecutable", "cursor-agent"), StringConfig("cursorHome", "")},
		InstallName:            "cursor",
		ManifestName:           "Cursor",
		Aliases:                []string{"cursor"},
		Installable:            true,
		Paths: PathLayout{
			GlobalBase: ".cursor", GlobalHookConfig: ".cursor/hooks.json",
			ProjectBase: ".cursor", ProjectHookConfig: ".cursor/hooks.json", ProjectManaged: ".cursor/rules/formal-gates.mdc",
		},
		Hook:              HookSpec{Kind: HookFlat, Protocol: ProtocolGeneric, GateEvent: "preToolUse", GateMatcher: "*", BindProvider: true},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,
	},
	{
		ID: DeepSeek, ReadCall: readDSHCall, ReadUsage: parseDSHTranscript, DelegateNativeCommands: true, EnvironmentKeys: []string{"DSH_SESSION_ID", "FORMAL_GATES_DSH_PLUGIN"}, ConfigurationKeys: []string{"DSH_HOME"},
		ReadControllerGrant:            readDSHControllerGrant,
		ExecutorLevels:                 dshExecutorLevels,
		DirectCommandTurn:              readDSHDirectCommandTurn,
		PagedFormClient:                "formal-gates-dsh",
		ParentEntry:                    dshParentEntry,
		DirectConfirmationPresentation: true,
		Configuration:                  []ConfigField{ExecutableConfig("dshExecutable", "dsh")},
		InstallName:                    "dsh",
		ManifestName:                   "DeepSeek Harness",
		Aliases:                        []string{"dsh", "deepseek", "deepseek-harness", "deepseek harness"},
		Installable:                    true,
		Paths:                          PathLayout{ProjectManaged: "AGENTS.md"},
		Hook:                           HookSpec{Kind: HookDSH, Protocol: ProtocolGeneric, GateEvent: "PreToolUse", GateMatcher: "*", BindProvider: true},
		LifecycleRequired:              true,
		Confirmation:                   ConfirmationHostPermission,
		Children:                       &ChildWorkers{Observe: Invocation.observeDSH, StopRetryTarget: Invocation.dshStopRetryTarget, RequiresRootToolAuthority: true, CapturedSession: true, ReportsWorkspace: true},
		// The ACP session reports efforts for the model it is asked about.
		ModelScopedSelection: true,
	},
	{
		ID: ZCode, ReadCall: readZcodeCall, ReadUsage: parseZCodeTranscript, EnvironmentKeys: []string{"ZCODE_PLUGIN_ROOT", "ZCODE_PLUGIN_ID", "ZCODE_PLUGIN_NAME"}, ConfigurationKeys: []string{"ZCODE_DATA_BASE_DIR"},
		Configuration: []ConfigField{ExecutableConfig("zcodeExecutable", "node"), StringConfig("zcodeScript", ""), StringConfig("zcodeHome", "")},
		InstallName:   "zcode",
		ManifestName:  "ZCode",
		Aliases:       []string{"zcode", "z-code"},
		Installable:   true,
		Paths: PathLayout{
			GlobalBase: ".zcode/skills", GlobalHookConfig: ".zcode/cli/config.json", GlobalManaged: ".zcode/AGENTS.md",
			ProjectBase: ".zcode/skills", ProjectHookConfig: ".zcode/config.json", ProjectManaged: "AGENTS.md",
		},
		PagedFormClient:   "zcode",
		Hook:              HookSpec{Kind: HookZCode, Protocol: ProtocolZCode, GateEvent: "PreToolUse", GateMatcher: ".*", TurnEndEvent: "Stop", LimitsTurnEnds: true, BindProvider: true},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,

		DelegateNativeCommands: true,
	},
	{
		ID: WorkBuddy, ReadCall: readWorkbuddyCall, ReadUsage: parseWorkBuddyTranscript, EnvironmentKeys: []string{"WORKBUDDY_APP_PATH"}, ConfigurationKeys: []string{"WORKBUDDY_CONFIG_DIR"}, InstallName: "workbuddy", ManifestName: "WorkBuddy",
		ReadDisplayedMessage:   readWorkBuddyDisplayedMessage,
		ConfirmationOutlet:     "在当前回复里直接输出",
		DelegateNativeCommands: true,
		Aliases:                []string{"workbuddy", "codebuddy", "cbc"}, Installable: true,
		Paths:             PathLayout{GlobalBase: ".codebuddy/skills", GlobalManaged: ".codebuddy/CODEBUDDY.md", ProjectBase: ".codebuddy/skills", ProjectManaged: "CODEBUDDY.md"},
		LifecycleRequired: true,
		Configuration:     []ConfigField{ExecutableConfig("workbuddyExecutable", "codebuddy"), StringConfig("workbuddyProductConfig", ""), StringConfig("workbuddyHome", "")},
		Hook:              HookSpec{BindProvider: true},
		Confirmation:      ConfirmationHostPermission,
	},
	{
		ID: Devin, InstallName: "devin", ManifestName: "Devin",
		DelegateNativeCommands: true,
		Aliases:                []string{"devin"}, Installable: true,
		Configuration: []ConfigField{ExecutableConfig("devinExecutable", "devin")},
		Paths: PathLayout{
			ProjectBase: ".devin/skills", ProjectHookConfig: ".devin/config.json", ProjectManaged: "AGENTS.md",
		},
		Hook:         HookSpec{Kind: HookNested, Protocol: ProtocolGeneric, GateEvent: "PreToolUse", GateMatcher: ".*", BindProvider: true, ProjectDirEnv: "DEVIN_PROJECT_DIR"},
		Confirmation: ConfirmationHostPermission,
	},
	{
		ID:      Default,
		Aliases: []string{"default"},
		Hook:    HookSpec{Kind: HookNested, Protocol: ProtocolGeneric},
	},
}

// manifestOnlyHosts lists the platforms whose packages share the readable
// guidance only; they have no installer or execution descriptor, but the
// payload manifest names them as explanation-level support entries.
var manifestOnlyHosts = []string{"Gemini", "OpenCode", "Windsurf"}

// ManifestOnlyNames returns the manifest names of platforms that share the
// readable guidance without an installer.
func ManifestOnlyNames() []string {
	return append([]string(nil), manifestOnlyHosts...)
}

type Adapter interface{ HostDescriptor() *Descriptor }

// NativePathResolver is the shared contract for each platform's own native
// path resolution: the adapter resolves its configured values into concrete
// paths and records where each value came from. A resolution error can identify
// an existing program through ErrNativeProgramRecognized.
type NativePathResolver interface {
	ResolveNativePaths(native, sources map[string]string) error
}

// ErrNativeProgramRecognized matches resolution errors that identify an existing
// program whose native execution capability is unavailable.
var ErrNativeProgramRecognized = errors.New("native execution program recognized")

func (d *Descriptor) HostDescriptor() *Descriptor {
	return d
}

var registryMu sync.RWMutex
var adapters []Adapter

// Register binds runtime capability to its original descriptor or adds one
// complete platform object. Configuration and evidence share that object.
func Register(adapter Adapter) error {
	if adapter == nil || adapter.HostDescriptor() == nil || strings.TrimSpace(adapter.HostDescriptor().ID) == "" {
		return fmt.Errorf("platform descriptor requires an ID")
	}
	d := adapter.HostDescriptor()
	registryMu.Lock()
	defer registryMu.Unlock()
	for _, existing := range adapters {
		if existing.HostDescriptor().ID == d.ID {
			return fmt.Errorf("platform %q is already registered", d.ID)
		}
	}
	for _, existing := range descriptors {
		if existing == d {
			adapters = append(adapters, adapter)
			return nil
		}
		for _, a := range append([]string{existing.ID}, existing.Aliases...) {
			for _, b := range append([]string{d.ID}, d.Aliases...) {
				if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
					return fmt.Errorf("platform alias %q is already registered", b)
				}
			}
		}
		if a, b := existing.CallSource, d.CallSource; a != nil && b != nil && b.Transport != "" && a.Transport == b.Transport {
			return fmt.Errorf("call source transport %q is already registered", b.Transport)
		}
		for _, a := range existing.Configuration {
			for _, b := range d.Configuration {
				if a.Name == b.Name {
					return fmt.Errorf("platform configuration field %q is already registered", b.Name)
				}
			}
		}
	}
	descriptors = append(descriptors, d)
	adapters = append(adapters, adapter)
	return nil
}

func LookupAdapter(value string) (Adapter, error) {
	d, err := Lookup(value)
	if err != nil {
		return nil, err
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	for _, a := range adapters {
		if a.HostDescriptor().ID == d.ID {
			return a, nil
		}
	}
	for _, known := range descriptors {
		if known.ID == d.ID {
			return known, nil
		}
	}
	return nil, fmt.Errorf("unsupported host %q", value)
}

// RegisteredAdapters preserves capability registration order.
func RegisteredAdapters() []Adapter {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return append([]Adapter(nil), adapters...)
}

// All returns a copy of the finite registry. Consumers that need to enumerate
// supported installable hosts should derive their view from this source rather
// than maintaining a second host list.
func All() []Descriptor {
	registryMu.RLock()
	defer registryMu.RUnlock()
	result := make([]Descriptor, len(descriptors))
	for i, d := range descriptors {
		result[i] = *d
	}
	return result
}

// ShowsFormPages reports whether the host behind an MCP client name shows a
// form one field per page.
func ShowsFormPages(client string) bool {
	return client != "" && slices.ContainsFunc(All(), func(descriptor Descriptor) bool { return descriptor.PagedFormClient == client })
}

// FromEnvironment names the host whose identity environment variables are set
// for this process. It reports false when no host or more than one host
// identifies itself, so callers never guess between hosts.
func FromEnvironment() (string, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	found := ""
	for _, descriptor := range descriptors {
		for _, key := range descriptor.EnvironmentKeys {
			if strings.TrimSpace(os.Getenv(key)) == "" {
				continue
			}
			if found != "" && found != descriptor.ID {
				return "", false
			}
			found = descriptor.ID
			break
		}
	}
	return found, found != ""
}

// InstallableNames returns the user-facing install names in registry order.
// CLI/help surfaces should derive their host list from this source rather than
// repeating a second finite list.
func InstallableNames() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	result := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Installable && descriptor.InstallName != "" {
			result = append(result, descriptor.InstallName)
		}
	}
	return result
}

// InstallableIDs returns canonical provider IDs for installable descriptors.
func InstallableIDs() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	result := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Installable {
			result = append(result, descriptor.ID)
		}
	}
	return result
}

func Lookup(value string) (Descriptor, error) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	normalized := strings.ToLower(strings.TrimSpace(value))
	for _, descriptor := range descriptors {
		if descriptor.ID == normalized {
			return *descriptor, nil
		}
		for _, alias := range descriptor.Aliases {
			if strings.ToLower(strings.TrimSpace(alias)) == normalized {
				return *descriptor, nil
			}
		}
	}
	return Descriptor{}, fmt.Errorf("unsupported host %q", value)
}

// ConfigField is a platform-owned editable string option. Defaults and validation
// live with its adapter, not in the common settings struct or loader.
type ConfigField struct {
	Executable bool
	Name       string
	Default    string
	Validate   func(string) error
}

// ExecutableConfig identifies the adapter's editable native program setting.
func ExecutableConfig(name, command string) ConfigField {
	field := StringConfig(name, command)
	field.Executable = true
	return field
}

func StringConfig(name, value string) ConfigField {
	return ConfigField{Name: name, Default: value, Validate: func(s string) error {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("%s: use a nonempty command/path or remove the field", name)
		}
		return nil
	}}
}

func Configuration() map[string]ConfigField {
	fields := map[string]ConfigField{}
	for _, d := range All() {
		for _, f := range d.Configuration {
			fields[f.Name] = f
		}
	}
	return fields
}

// CurrentSession reads the session identity supplied by this host.
func (d Descriptor) CurrentSession() string {
	return os.Getenv(d.SessionEnvironmentKey)
}
