package host

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// Grant is a session's side-effect authority in the vocabulary every platform
// declares and every runner choice compares. Each dimension lists its values
// from narrowest to widest.
type Grant struct {
	Write      string `json:"write"`
	Read       string `json:"read"`
	Network    string `json:"network"`
	Escalation string `json:"escalation"`
}

const (
	WriteNone = "none"
	// WriteWorkspace covers the execution workspace and the session's
	// temporary directories.
	WriteWorkspace = "workspace"
	WriteAll       = "all"

	ReadWorkspace = "workspace"
	// ReadRestricted is broad read access that excludes locations such as
	// credential directories.
	ReadRestricted = "restricted"
	ReadAll        = "all"

	NetworkOff = "off"
	NetworkOn  = "on"

	// Escalation is what happens to an action beyond the grant. Independent
	// runners are non-interactive, so they declare only deny or allow.
	EscalationDeny  = "deny"
	EscalationAsk   = "ask"
	EscalationAllow = "allow"
)

var grantDimensions = []struct {
	name   string
	value  func(Grant) string
	values []string
}{
	{"file write", func(g Grant) string { return g.Write }, []string{WriteNone, WriteWorkspace, WriteAll}},
	{"file read", func(g Grant) string { return g.Read }, []string{ReadWorkspace, ReadRestricted, ReadAll}},
	{"network", func(g Grant) string { return g.Network }, []string{NetworkOff, NetworkOn}},
	{"escalation", func(g Grant) string { return g.Escalation }, []string{EscalationDeny, EscalationAsk, EscalationAllow}},
}

// Widens lists the dimensions on which g is wider than limit; g is no wider
// than limit when the list is empty.
func (g Grant) Widens(limit Grant) []string {
	var widened []string
	for _, dimension := range grantDimensions {
		if slices.Index(dimension.values, dimension.value(g)) > slices.Index(dimension.values, dimension.value(limit)) {
			widened = append(widened, dimension.name)
		}
	}
	return widened
}

// Unconfined reports that files and network carry no sandbox limit.
func (g Grant) Unconfined() bool {
	return g.Write == WriteAll && g.Read == ReadAll && g.Network == NetworkOn
}

func (g Grant) String() string {
	values := make([]string, len(grantDimensions))
	for i, dimension := range grantDimensions {
		values[i] = dimension.name + " " + dimension.value(g)
	}
	return strings.Join(values, ", ")
}

// Confinement is a controlling host's sandbox lent as a command-independent
// launch prefix: a process runs confined as Argv followed by its own argv,
// with Environment added to the environment it starts with. Argv names the
// program that applies the sandbox and ends with the separator that program
// expects before the confined argv.
type Confinement struct {
	Argv        []string          `json:"argv"`
	Environment map[string]string `json:"environment,omitempty"`
}

// MissingLauncher distinguishes a declared sandbox with no usable launcher
// from a host call with no sandbox metadata.
func (c *Confinement) MissingLauncher() bool {
	return c != nil && (len(c.Argv) == 0 || !filepath.IsAbs(c.Argv[0]))
}

// Equal reports that two lent sandboxes, either possibly absent, start
// processes the same way.
func (c *Confinement) Equal(other *Confinement) bool {
	if c == nil || other == nil {
		return c == other
	}
	return slices.Equal(c.Argv, other.Argv) && maps.Equal(c.Environment, other.Environment)
}

// ExecutorLevel is a native setting an independent runner applies and reads
// back, with the grant it confers.
type ExecutorLevel struct {
	Sandbox  string `json:"sandbox"`
	Approval string `json:"approval"`
	Grant    Grant  `json:"grant"`
}

// ExecutionGrantField is the runtime binding key of a runner request that
// carries its signed ExecutionGrant.
const ExecutionGrantField = "execution_grant"

// Execution grant methods name how a runner holds the controlling session's
// authority.
const (
	// GrantExecutor applies one of the runner's own declared levels.
	GrantExecutor = "executor"
	// GrantHandoff runs the runner's commands in the controlling session.
	GrantHandoff = "handoff"
	// GrantConfinement runs the runner's commands and checks in the
	// controller's lent sandbox.
	GrantConfinement = "confinement"
	// GrantInherit keeps native inheritance or managed tools only. Its
	// Confinement covers the checks formal-gates runs.
	GrantInherit = "inherit"
)

// ExecutionGrant is the authority a runner is signed with, carried in its
// request as binding.execution_grant. Controller is the controlling session's
// grant the choice was made from; Executor, Handoff or Confinement carries
// the choice its Method names.
type ExecutionGrant struct {
	Method      string          `json:"method"`
	Controller  Grant           `json:"controller"`
	Executor    *ExecutorLevel  `json:"executor,omitempty"`
	Handoff     *CommandHandoff `json:"handoff,omitempty"`
	Confinement *Confinement    `json:"confinement,omitempty"`
}

// ControllerCommands reports that the runner's commands run under the
// controller through run_command instead of its native tools.
func (g ExecutionGrant) ControllerCommands() bool {
	return g.Method == GrantHandoff || g.Method == GrantConfinement
}

// CommandHandoff identifies the controlling conversation that runs a runner's
// handed-over commands, the command policy it was verified with, and whether
// it also runs the runner's edit checks.
type CommandHandoff struct {
	Provider   string `json:"provider"`
	Parent     string `json:"parent"`
	Policy     string `json:"policy,omitempty"`
	EditChecks bool   `json:"editChecks,omitempty"`
}

// ErrUnmappableGrant marks a controller permission that has no shared grant,
// which selection treats like a controller that declares none.
var ErrUnmappableGrant = errors.New("the controller permission has no shared grant")

func unmappableGrant(format string, values ...any) error {
	return fmt.Errorf("%w: %s", ErrUnmappableGrant, fmt.Sprintf(format, values...))
}

// pathWithin reports whether path is root or lies beneath it.
func pathWithin(path, root string) bool {
	if !filepath.IsAbs(path) || !filepath.IsAbs(root) {
		return false
	}
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
