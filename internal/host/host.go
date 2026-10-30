// Package host owns platform descriptions and native evidence interpretation.
// It has no dependency on the engine, settings loader or execution transport.
package host

import (
	"fmt"
	"io"
	"os"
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
	// ConfirmationConversation records startup requested by the model after
	// the user confirms the displayed intake and configuration in conversation.
	ConfirmationConversation ConfirmationChannel = "conversation"
	// ConfirmationElicitation sends a confirmation-only form for the original
	// operation. The host's permission policy decides whether to prompt or
	// accept without interaction. It is the zero-value default.
	ConfirmationElicitation ConfirmationChannel = ""
	// ConfirmationHostPermission treats the host's tool-call permission gate
	// as the approval authority: the host decides before the call reaches the
	// service, so an arrived call is already confirmed by that gate.
	ConfirmationHostPermission ConfirmationChannel = "host-permission"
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
	// BindProvider appends --provider <id> to the installed gate hook command.
	BindProvider bool
	// ProjectDirEnv names the environment variable holding the project
	// directory when the hook payload carries no cwd.
	ProjectDirEnv string
}

type Descriptor struct {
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
}

var descriptors = []*Descriptor{
	{
		ID: Claude, ReadUsage: parseClaudeTranscript, EnvironmentKeys: []string{"CLAUDE_CODE_ENTRYPOINT"}, ConfigurationKeys: []string{"CLAUDE_CONFIG_DIR"},
		Configuration: []ConfigField{StringConfig("claudeExecutable", "claude"), StringConfig("claudeHome", "")},
		InstallName:   "claude",
		ManifestName:  "Claude Code",
		Aliases:       []string{"claude", "claude-code", "claude code"},
		Installable:   true,
		Paths: PathLayout{
			GlobalBase: ".claude/skills", GlobalHookConfig: ".claude/settings.json", GlobalManaged: ".claude/CLAUDE.md",
			ProjectBase: ".claude/skills", ProjectHookConfig: ".claude/settings.json", ProjectManaged: "CLAUDE.md",
		},
		Hook:              HookSpec{Kind: HookNested, Protocol: ProtocolGeneric, GateEvent: "PreToolUse", GateMatcher: "*", BindProvider: true},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,
		Children: &ChildWorkers{
			ConfigRootKey:    "claudeConfigRoot",
			FindInvocation:   findClaudeChild,
			ContinuedInput:   func(prompt string) string { return ClaudeInput(prompt, true) },
			ReportsWorkspace: true,
			ModelMatches:     ClaudeModelMatches,
		},
	},
	{
		ID: Codex, ReadUsage: parseCodexTranscript, EnvironmentKeys: []string{"CODEX_THREAD_ID"}, ConfigurationKeys: []string{"CODEX_HOME"},
		Configuration: []ConfigField{StringConfig("codexExecutable", "codex"), StringConfig("codexHome", "")},
		InstallName:   "codex",
		ManifestName:  "Codex",
		Aliases:       []string{"codex"},
		Installable:   true,
		Paths: PathLayout{
			GlobalBase: ".codex/skills", GlobalHookConfig: ".codex/hooks.json", GlobalManaged: ".codex/AGENTS.md",
			ProjectBase: ".codex/skills", ProjectHookConfig: ".codex/hooks.json", ProjectManaged: "AGENTS.md",
		},
		Hook:              HookSpec{Kind: HookNested, Protocol: ProtocolCodex, GateEvent: "PreToolUse", GateMatcher: ".*", GateTimeout: true, BindProvider: true},
		LifecycleRequired: true,
		Children: &ChildWorkers{
			ConfigRootKey:     "codexConfigRoot",
			FindInvocation:    findCodexChild,
			Caller:            codexCaller,
			DispatchCall:      codexDispatchCall,
			UsageInHostRecord: true,
			ReportsEffort:     true,
		},
	},
	{
		ID: Cursor, EnvironmentKeys: []string{"CURSOR_TRACE_ID", "CURSOR_RUNTIME"},
		Configuration: []ConfigField{StringConfig("cursorExecutable", "cursor-agent"), StringConfig("cursorHome", "")},
		InstallName:   "cursor",
		ManifestName:  "Cursor",
		Aliases:       []string{"cursor"},
		Installable:   true,
		Paths: PathLayout{
			GlobalBase: ".cursor", GlobalHookConfig: ".cursor/hooks.json",
			ProjectBase: ".cursor", ProjectHookConfig: ".cursor/hooks.json", ProjectManaged: ".cursor/rules/formal-gates.mdc",
		},
		Hook:              HookSpec{Kind: HookFlat, Protocol: ProtocolGeneric, GateEvent: "preToolUse", GateMatcher: "*"},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,
	},
	{
		ID: DeepSeek, ReadUsage: parseDSHTranscript, EnvironmentKeys: []string{"DSH_SESSION_ID", "FORMAL_GATES_DSH_PLUGIN"}, ConfigurationKeys: []string{"DSH_HOME"},
		Configuration:     []ConfigField{StringConfig("dshExecutable", "dsh")},
		InstallName:       "dsh",
		ManifestName:      "DeepSeek Harness",
		Aliases:           []string{"dsh", "deepseek", "deepseek-harness", "deepseek harness"},
		Installable:       true,
		Paths:             PathLayout{ProjectManaged: "AGENTS.md"},
		Hook:              HookSpec{Kind: HookDSH, Protocol: ProtocolGeneric, GateEvent: "PreToolUse", GateMatcher: "*", BindProvider: true},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,
		Children:          &ChildWorkers{ReportsWorkspace: true},
	},
	{
		ID: ZCode, ReadUsage: parseZCodeTranscript, EnvironmentKeys: []string{"ZCODE_PLUGIN_ROOT", "ZCODE_PLUGIN_ID", "ZCODE_PLUGIN_NAME"},
		Configuration: []ConfigField{StringConfig("zcodeExecutable", "node"), StringConfig("zcodeScript", ""), StringConfig("zcodeHome", "")},
		InstallName:   "zcode",
		ManifestName:  "ZCode",
		Aliases:       []string{"zcode", "z-code"},
		Installable:   true,
		Paths: PathLayout{
			GlobalBase: ".zcode/skills", GlobalHookConfig: ".zcode/cli/config.json", GlobalManaged: ".zcode/AGENTS.md",
			ProjectBase: ".zcode/skills", ProjectManaged: "AGENTS.md",
		},
		Hook:              HookSpec{Kind: HookZCode, Protocol: ProtocolZCode, GateEvent: "PreToolUse", GateMatcher: ".*", BindProvider: true},
		LifecycleRequired: true,
		Confirmation:      ConfirmationHostPermission,
	},
	{
		ID: WorkBuddy, ReadUsage: parseWorkBuddyTranscript, EnvironmentKeys: []string{"WORKBUDDY_APP_PATH"}, ConfigurationKeys: []string{"WORKBUDDY_CONFIG_DIR"}, InstallName: "workbuddy", ManifestName: "WorkBuddy",
		Aliases: []string{"workbuddy", "codebuddy", "cbc"}, Installable: true,
		Paths:             PathLayout{GlobalBase: ".codebuddy/skills", GlobalManaged: ".codebuddy/CODEBUDDY.md", ProjectBase: ".codebuddy/skills", ProjectManaged: "CODEBUDDY.md"},
		LifecycleRequired: true,
		Configuration:     []ConfigField{StringConfig("workbuddyExecutable", "codebuddy"), StringConfig("workbuddyProductConfig", ""), StringConfig("workbuddyHome", "")},
		Hook:              HookSpec{BindProvider: true},
		Confirmation:      ConfirmationHostPermission,
	},
	{
		ID: Devin, InstallName: "devin", ManifestName: "Devin",
		Aliases: []string{"devin"}, Installable: true,
		Configuration: []ConfigField{StringConfig("devinExecutable", "devin")},
		Paths: PathLayout{
			ProjectBase: ".devin/skills", ProjectHookConfig: ".devin/config.json", ProjectManaged: "AGENTS.md",
		},
		Hook:         HookSpec{Kind: HookNested, Protocol: ProtocolGeneric, GateEvent: "PreToolUse", GateMatcher: ".*", BindProvider: true, ProjectDirEnv: "DEVIN_PROJECT_DIR"},
		Confirmation: ConfirmationHostPermission,
	},
	{
		ID:                Default,
		InstallName:       "",
		ManifestName:      "",
		Aliases:           []string{"default"},
		Installable:       false,
		Hook:              HookSpec{Kind: HookNested, Protocol: ProtocolGeneric},
		LifecycleRequired: false,
	},
}

// manifestOnlyHosts lists the platforms whose packages share the readable
// guidance only; they have no installer or execution descriptor, but the
// payload manifest names them as explanation-level support entries.
var manifestOnlyHosts = []string{"Gemini", "OpenCode", "Windsurf"}

// ManifestOnlyNames returns the manifest names of platforms that share the
// readable guidance without an installer.
func ManifestOnlyNames() []string { return append([]string(nil), manifestOnlyHosts...) }

type Adapter interface{ HostDescriptor() *Descriptor }

// NativePathResolver is the shared contract for each platform's own native
// path resolution: the adapter resolves its configured values into concrete
// paths and records where each value came from.
type NativePathResolver interface {
	ResolveNativePaths(native, sources map[string]string) error
}

// NativeFixture is the path-only value set canary and test fixtures supply so a
// platform's native configuration resolves without an installed host.
type NativeFixture struct {
	Executable string
	ScriptDir  string
	Home       string
}

// NativeFixtureProvider is implemented by platform adapters that resolve native
// paths. The platform owns which of its own configuration fields the fixture
// binds (and any file its resolver needs); common layers only provide the
// values above and never name a platform or one of its fields.
type NativeFixtureProvider interface {
	FixtureNativePaths(NativeFixture) (map[string]string, error)
}

func (d *Descriptor) HostDescriptor() *Descriptor { return d }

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
	result := make([]Descriptor, len(descriptors))
	for i, d := range descriptors {
		result[i] = *d
	}
	return result
}

// FromEnvironment names the host whose identity environment variables are set
// for this process. It reports false when no host or more than one host
// identifies itself, so callers never guess between hosts.
func FromEnvironment() (string, bool) {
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
	result := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Installable {
			result = append(result, descriptor.ID)
		}
	}
	return result
}

func Lookup(value string) (Descriptor, error) {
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
	Name     string
	Default  string
	Validate func(string) error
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
