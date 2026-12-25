package installation

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/host"
)

// platformAdapter bundles the pieces a host cannot express in host.Descriptor:
// custom path resolution, hook writers, hook state files, MCP control
// configuration, and retired lifecycle hook events.
type platformAdapter struct {
	paths             installPathResolver
	hook              hookCapability
	hookStatePath     func(hookConfig string) string
	controlPaths      func(target installTarget) []string
	controlDocument   func(target installTarget, path string, before []byte, remove bool) ([]byte, error)
	retiredHookEvents []string
	// retiredBareGate marks platforms whose historical installs left a gate
	// hook command without --provider.
	retiredBareGate bool
}

var genericHook = hookCapability{configure: configureGenericInstallHook, remove: removeGenericInstallHooks, document: configureGenericHookDocument, registered: hasGenericHookRegistration}

// platformAdapters is keyed by platform ID (host.Descriptor.ID). The table is
// built in init because its function values reach retiredLifecycleHookEvents,
// which reads this same map.
var platformAdapters map[string]platformAdapter

func init() {
	claudeHook := genericHook
	claudeHook.generatedFiles, claudeHook.drivers = claudeHookFiles, []hostDriver{claudeWorkerDriver}
	codexHook := genericHook
	codexHook.drivers = []hostDriver{codexWorkerDriver}
	platformAdapters = map[string]platformAdapter{
		host.Claude: {
			hook:              claudeHook,
			retiredHookEvents: []string{"SubagentStart", "SubagentStop"},
		},
		host.Codex: {
			hook:              codexHook,
			controlPaths:      controlSiblingPaths("config.toml"),
			controlDocument:   codexControlDocument,
			retiredHookEvents: []string{"SubagentStart", "SubagentStop"},
			retiredBareGate:   true,
		},
		host.Cursor: {
			hook: genericHook,
			controlPaths: func(target installTarget) []string {
				return []string{filepath.Join(filepath.Dir(target.targetPath), "mcp.json")}
			},
			controlDocument:   jsonServerControl("Cursor", []string{"mcpServers"}, "", ""),
			retiredHookEvents: []string{"subagentStart", "subagentStop"},
		},
		host.DeepSeek: {
			paths:             dshInstallTargetPaths,
			hook:              hookCapability{configure: configureDshHook, remove: removeDshHook, registered: hasDshHookRegistration, generatedFiles: dshHookFiles, drivers: []hostDriver{dshPluginDriver, dshClientDriver, dshPluginManifest}},
			retiredHookEvents: []string{"SubagentStart", "SubagentStop"},
		},
		host.ZCode: {
			hook:              hookCapability{configure: configureZCodeHook, remove: removeZCodeHook, document: configureZCodeHookDocument},
			hookStatePath:     zcodeHookStatePath,
			controlPaths:      zcodeControlPaths,
			controlDocument:   jsonServerControl("ZCode", []string{"mcp", "servers"}, "stdio", "timeoutMs"),
			retiredHookEvents: []string{"PreToolUse", "PostToolUse", "PostToolUseFailure"},
		},
		host.WorkBuddy: {
			hook:            genericHook,
			controlPaths:    workbuddyControlPaths,
			controlDocument: jsonServerControl("WorkBuddy", []string{"mcpServers"}, "", ""),
		},
		host.Devin: {
			paths: func(home, project, scope, _ string) (string, string, string, error) {
				base, hooks, rules := devinInstallTargetPaths(home, project, scope)
				return base, hooks, rules, nil
			},
			hook:            genericHook,
			controlPaths:    controlSiblingPaths("mcp_config.json"),
			controlDocument: jsonServerControl("Devin", []string{"mcpServers"}, "", ""),
		},
	}
}

// platformAdapterFor resolves a host name or alias to its install adapter.
func platformAdapterFor(hostName string) (platformAdapter, error) {
	descriptor, err := host.Lookup(hostName)
	if err != nil {
		return platformAdapter{}, err
	}
	adapter, ok := platformAdapters[descriptor.ID]
	if !ok {
		return platformAdapter{}, fmt.Errorf("host %q has no install adapter", descriptor.ID)
	}
	return adapter, nil
}

// Only a platform with its own path resolver can select among registered
// global packages using an explicit host configuration directory.
func hasExplicitInstallHome(provider string) bool {
	if platformAdapters[provider].paths == nil {
		return false
	}
	descriptor, err := host.Lookup(provider)
	return err == nil && slices.ContainsFunc(descriptor.ConfigurationKeys, func(key string) bool {
		return strings.TrimSpace(os.Getenv(key)) != ""
	})
}

// controlSiblingPaths resolves an MCP configuration file next to the
// installation's parent directory.
func controlSiblingPaths(name string) func(installTarget) []string {
	return func(target installTarget) []string {
		return []string{filepath.Join(filepath.Dir(filepath.Dir(target.targetPath)), name)}
	}
}

func zcodeControlPaths(target installTarget) []string {
	if target.hookConfig != "" {
		return []string{target.hookConfig}
	}
	return controlSiblingPaths("config.json")(target)
}

func workbuddyControlPaths(target installTarget) []string {
	cliRoot := filepath.Dir(filepath.Dir(target.targetPath))
	root := filepath.Dir(cliRoot)
	if target.scope == "project" {
		return []string{activeControlPath(filepath.Join(root, ".mcp.json"), filepath.Join(root, "mcp.json"))}
	}
	legacyRoot := root
	if configured := strings.TrimSpace(os.Getenv("CODEBUDDY_CONFIG_DIR")); configured != "" {
		cliRoot = configured
		legacyRoot = configured
	}
	desktopRoot := strings.TrimSpace(os.Getenv("WORKBUDDY_CONFIG_DIR"))
	if desktopRoot == "" {
		desktopRoot = filepath.Join(root, ".workbuddy")
	}
	// CodeBuddy reads the first existing configuration for each scope.
	cli := activeControlPath(filepath.Join(cliRoot, ".mcp.json"), filepath.Join(cliRoot, "mcp.json"), filepath.Join(legacyRoot, ".codebuddy.json"))
	return []string{cli, filepath.Join(desktopRoot, "mcp.json")}
}

func activeControlPath(paths ...string) string {
	for _, path := range paths {
		if exists(path) {
			return path
		}
	}
	return paths[0]
}
