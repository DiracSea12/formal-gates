package host

import "encoding/json"

// ChildWorkers describes how a host runs the native child agents formal-gates
// dispatches to it. Common code reads these facts instead of naming platforms;
// a host without a program-callable child API has none.
type ChildWorkers struct {
	// ConfigRootKey names the frozen native setting that holds the host's
	// configuration root, where its own conversation records live.
	ConfigRootKey string
	// FindInvocation resolves the child the host started itself for a
	// reservation, from the host's own records. Nil means formal-gates names
	// the child session, keeps its transcript in the execution directory and
	// publishes the reference the host starts from.
	FindInvocation func(nativeHome string, reserved Invocation, taskName string) (Invocation, error)
	// ContinuedInput is the prompt as the host delivers it to a continued
	// child; nil means the prompt arrives unchanged.
	ContinuedInput func(prompt string) string
	// UsageInHostRecord means usage is read from the host's conversation
	// record, which keeps every turn of a continued child, so an execution
	// counts only the turns after the one it continues. Otherwise each
	// execution has its own event file in its directory.
	UsageInHostRecord bool
	// ReportsWorkspace and ReportsEffort name the facts a child turn records.
	ReportsWorkspace, ReportsEffort bool
	// ModelMatches compares an issued model with the observed one; nil means
	// they must be equal.
	ModelMatches func(requested, observed string) bool
	// Caller verifies, from the host's records, the conversation turn calling
	// a dispatch. Nil means the caller cannot be verified, so a child is only
	// continued from the conversation that started it.
	Caller func(nativeHome, parent string, metadata json.RawMessage) (Invocation, error)
	// DispatchCall verifies, from the host's records, that a reported
	// dispatch error came from a tool call of the calling turn, and returns
	// the native operation and input that dispatch projected. Nil means the
	// host does not report dispatch errors.
	DispatchCall func(nativeHome string, child Invocation, metadata json.RawMessage, dispatch ChildDispatch) (operation string, input map[string]any, err error)
}

// ChildDispatch is the native dispatch formal-gates asks the calling
// conversation to make for one child.
type ChildDispatch struct {
	TaskName, Prompt, Model, Effort string
}

// ProgramSession reports whether formal-gates names and records the child
// session itself rather than finding the one the host started.
func (c *ChildWorkers) ProgramSession() bool {
	return c.FindInvocation == nil
}

// SameModel reports whether the observed model is the issued one.
func (c *ChildWorkers) SameModel(requested, observed string) bool {
	if c.ModelMatches != nil {
		return c.ModelMatches(requested, observed)
	}
	return requested == "" || requested == observed
}

// DeliveredInputs lists the forms in which the host may deliver prompt.
func (c *ChildWorkers) DeliveredInputs(prompt string) []string {
	if c.ContinuedInput == nil {
		return []string{prompt}
	}
	return []string{prompt, c.ContinuedInput(prompt)}
}
