package host

import (
	"encoding/json"
	"fmt"
)

// ChildWorkers describes the original native child and evidence capabilities.
// It carries no workflow identity or recovery policy.
type ChildWorkers struct {
	DecodeInvocation                func(json.RawMessage) (Invocation, error)
	Observe                         func(Invocation) (InvocationThread, InvocationTurn, error)
	StopTargetActive                func(Invocation) (bool, error)
	StopRetryTarget                 func(Invocation, string) bool
	RequiresRootToolAuthority       bool
	CapturedSession                 bool
	UsageInHostRecord               bool
	ReportsWorkspace, ReportsEffort bool
	ModelMatches                    func(requested, observed string) bool
}

// ControllerChild reports whether executor's work runs as native children of
// the controlling session. Any other work runs in a session of its own, also
// on the controller's platform when the program cannot call its children.
func ControllerChild(controller, executor string) bool {
	descriptor, err := Lookup(executor)
	return err == nil && descriptor.Children != nil && executor == controller
}

// ReadChildInvocation projects the original handle through its host's codec.
func ReadChildInvocation(provider string, payload json.RawMessage) (Invocation, error) {
	descriptor, err := Lookup(provider)
	if err != nil {
		return Invocation{}, err
	}
	return descriptor.ReadChildInvocation(payload)
}

func (descriptor Descriptor) ReadChildInvocation(payload json.RawMessage) (Invocation, error) {
	if descriptor.Children == nil {
		return Invocation{}, fmt.Errorf("native child invocation is unavailable for %s", descriptor.ID)
	}
	if decode := descriptor.Children.DecodeInvocation; decode != nil {
		return decode(payload)
	}
	return readCanonicalInvocation(payload)
}

func readCanonicalInvocation(payload json.RawMessage) (Invocation, error) {
	var invocation Invocation
	err := json.Unmarshal(payload, &invocation)
	return invocation, err
}

func (c *ChildWorkers) SameModel(requested, observed string) bool {
	if c.ModelMatches != nil {
		return c.ModelMatches(requested, observed)
	}
	return requested == "" || requested == observed
}

func (ref Invocation) dshStopRetryTarget(locator string) bool {
	return ref.Provider == DeepSeek && ref.Session == locator && ref.RunID != ""
}

// CheckOptions validates the fields accepted by the native child interfaces.
// Their model and effort parameters do not carry runner configuration options.
func (c *ChildWorkers) CheckOptions(options map[string]string) error {
	if len(options) != 0 {
		return fmt.Errorf("HOST_OPTIONS_UNAVAILABLE: native child interface cannot receive configured model options")
	}
	return nil
}
