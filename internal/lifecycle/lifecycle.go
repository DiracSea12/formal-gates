package lifecycle

import "strings"

const (
	Verified    = "VERIFIED"
	Rejected    = "REJECTED"
	Unavailable = "UNAVAILABLE"
)

type Verification struct {
	Outcome       string `json:"outcome"`
	Provider      string `json:"provider,omitempty"`
	DispatchID    string `json:"dispatchId"`
	ExecutionID   string `json:"executionId,omitempty"`
	Identity      string `json:"identity,omitempty"`
	StartObserved bool   `json:"startObserved"`
	StopObserved  bool   `json:"stopObserved"`
	Source        string `json:"source,omitempty"`
	Diagnostic    string `json:"diagnostic"`
}

func CleanRoot(root string) string {
	if strings.TrimSpace(root) == "" {
		return "."
	}
	return root
}
