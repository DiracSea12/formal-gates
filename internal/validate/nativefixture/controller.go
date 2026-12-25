package nativefixture

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"formal-gates/internal/host"
)

// Controller binds the canary's synthetic parent. Its local checks run
// directly with the process's inherited rights and cannot request escalation.
// Hosts that require live grants read these records only in the fixture home.
func Controller(provider, root string, fixture Options) (host.Call, error) {
	if !filepath.IsAbs(fixture.Home) {
		return host.Call{}, fmt.Errorf("portable controller requires an isolated home")
	}
	session, err := host.NewSessionID()
	if err != nil {
		return host.Call{}, err
	}
	call := host.Call{Provider: provider, Session: session, Workspace: root, Owner: host.CallOwner{Session: session}}
	switch provider {
	case host.Codex:
		now := time.Now().UTC()
		directory := filepath.Join(fixture.Home, ".codex", "sessions", now.Format("2006/01/02"))
		if err := os.MkdirAll(directory, 0700); err != nil {
			return host.Call{}, err
		}
		call.Turn, err = host.NewSessionID()
		if err != nil {
			return host.Call{}, err
		}
		path := filepath.Join(directory, "rollout-"+now.Format("2006-01-02T15-04-05")+"-"+session+".jsonl")
		rollout := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"%s","source":"cli"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"%s"}}
{"type":"turn_context","payload":{"turn_id":"%s","model":"portable-canary","approval_policy":"never","permission_profile":{"type":"disabled"}}}
`, session, call.Turn, call.Turn)
		return call, os.WriteFile(path, []byte(rollout), 0600)
	case host.DeepSeek:
		call.Owner.Provider = provider
		call.Owner.Transcript = filepath.Join(fixture.Home, session+".jsonl")
		if err := os.WriteFile(call.Owner.Transcript, nil, 0600); err != nil {
			return host.Call{}, err
		}
		call.NativeCommandPolicy = filepath.Join(fixture.Home, session+"-authority.json")
		record, err := json.Marshal(map[string]any{"session": session, "transcript": call.Owner.Transcript, "workspaceRoot": root, "mode": "danger-full-access", "pid": os.Getpid()})
		if err != nil {
			return host.Call{}, err
		}
		return call, os.WriteFile(call.NativeCommandPolicy, record, 0600)
	}
	return call, nil
}
