package facade

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/cost"
	"formal-gates/internal/engine/decision"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
)

func (f *Facade) hostWorkerOwningSession() (string, error) {
	current := f
	for {
		snap, err := current.engine.Load()
		if err != nil {
			return "", err
		}
		if snap.State.OwnerSession != "" {
			return snap.State.OwnerSession, nil
		}
		request, err := current.request()
		if err != nil {
			return "", err
		}
		if request.MasterRunID == "" {
			return "", nil
		}
		current, err = Open(f.root, request.MasterRunID, f.runtimeFiles)
		if err != nil {
			return "", err
		}
	}
}

// HostWorkerDispatchPrompt addresses the original material, leaving business
// instructions and managed tool schemas with their existing claim owner.
func HostWorkerDispatchPrompt(material WorkerMaterial, resumeActionID string) string {
	prompt := fmt.Sprintf("Use the formal-gates worker tool with operation=claim and material=%q. Read the returned original prompt completely and perform that issued action using its managed tools. Submit its result with worker operation=submit and this exact material path.", material.Path)
	if resumeActionID != "" {
		prompt += fmt.Sprintf(" This is the original signed continuation %q.", resumeActionID)
	}
	return prompt
}

func HostWorkerTaskName(material WorkerMaterial) string {
	digest := strings.TrimPrefix(material.Digest, "sha256:")
	return "worker_" + digest[:min(52, len(digest))]
}

// PrepareHostWorker reserves a native child in the original invocation payload
// before dispatch. Reentry observes this same reservation; it cannot replace it.
func (f *Facade) PrepareHostWorker(material WorkerMaterial, resumeActionID, parent string, metadata ...json.RawMessage) (HostWorkerProjection, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return HostWorkerProjection{}, err
	}
	defer release()
	request, _, directory, original, err := f.workerExecutionRequest(material, resumeActionID)
	if err != nil {
		return HostWorkerProjection{}, err
	}
	projection := HostWorkerProjection{Request: request, Directory: directory, Material: original, State: "pending"}
	descriptor, err := host.Lookup(fmt.Sprint(request["provider"]))
	if err != nil || descriptor.ID != host.DeepSeek && descriptor.ID != host.Claude && descriptor.ID != host.Codex {
		return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: native child dispatch is unavailable for %v", request["provider"])
	}
	if len(nativeRequestOptions(request)) != 0 {
		return projection, fmt.Errorf("HOST_OPTIONS_UNAVAILABLE: %s native child options are unavailable", descriptor.InstallName)
	}
	snap, err := f.engine.Load()
	if err != nil {
		return projection, err
	}
	owner, err := f.hostWorkerOwningSession()
	if err != nil {
		return projection, err
	}
	if parent == "" {
		return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native conversation is unavailable")
	}
	if request["host"] != nil {
		ref, err := hostInvocation(request)
		projection.Identity = ref.Session
		if err != nil {
			return projection, err
		}
		if ref.Platform() != descriptor.ID {
			return projection, fmt.Errorf("host child reservation differs from its original parent/provider")
		}
		if ref.Parent != parent {
			if descriptor.ID != host.Codex || len(metadata) != 1 {
				return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller cannot be verified")
			}
			nativeHome := ""
			if snap.State.Settings != nil {
				nativeHome = snap.State.Settings.Values.Native["codexConfigRoot"]
			}
			read := func() (decision.Observation, error) {
				controller, err := hostWorkerCodexController(parent, nativeHome, metadata[0])
				if err != nil {
					return decision.Observation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller cannot be verified: %w", err)
				}
				return decision.Observation{Facts: []decision.Fact{{Source: decision.SourceHost, Key: "native-controller:" + parent, Value: controlDigest(controller)}}}, nil
			}
			facts, err := read()
			if err != nil {
				return projection, err
			}
			recordUnmetered := func(session string) error {
				known, err := f.unmeteredController()
				if err != nil {
					return err
				}
				entry := cost.OwnerCost{Source: cost.SourceUnavailable, Reason: unmeteredControllerReason}
				if !known {
					entry.UnmeteredSession = session
				}
				return f.engine.RecordOwnerCost(entry, protocol.Observation{Facts: facts, Read: read})
			}
			if parent != owner {
				if err := recordUnmetered(parent); err != nil {
					return projection, err
				}
			}
			if ref.Platform() == host.Codex && ref.Turn == "" {
				err = f.bindHostWorker(request, directory, "", "")
				if err == nil {
					ref, err = hostInvocation(request)
					projection.Identity = ref.Session
				}
			}
			if err == nil {
				var value worker.Material
				value, err = readWorkerMaterial(original)
				if err == nil {
					_, _, err = f.verifyHostWorker(request, value)
				}
			}
			if err != nil {
				return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the original native dispatch outcome is unknown in another conversation: %w", err)
			}
			if parent == owner {
				if err := recordUnmetered(ref.Parent); err != nil {
					return projection, err
				}
			}
		}
		return projection, nil
	}
	if _, err := os.Stat(filepath.Join(directory, "owner")); err == nil {
		return projection, fmt.Errorf("worker already has an independent native invocation")
	} else if !os.IsNotExist(err) {
		return projection, err
	}
	session := ""
	var previousSource host.Invocation
	if resumeActionID == "" {
		previous, err := f.hostWorkerContinuation(snap.State, original)
		if err != nil {
			return projection, err
		}
		if previous != nil {
			ref, err := hostInvocation(previous.request)
			if err != nil {
				return projection, err
			}
			session = ref.Session
			previousSource = ref
		}
	}
	if resumeActionID != "" {
		_, identity, err := snap.State.WorkerExecutionIdentity(original.ActionID, original.AttemptID, resumeActionID, f.definition)
		if err != nil {
			return projection, err
		}
		if identity != "" {
			session = identity
			invocations, err := claimedWorkerInvocations(f.root, f.runID, material.ActionID, material.AttemptID)
			if err != nil {
				return projection, err
			}
			for _, invocation := range invocations {
				ref, err := hostInvocation(invocation.request)
				if err != nil {
					return projection, err
				}
				if ref.Session == identity && invocation.binding.ResumeActionID == "" {
					previousSource = ref
				}
			}
		}
	}
	if session != "" && previousSource.Parent != parent {
		return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the original native child cannot be continued from this conversation")
	}
	if descriptor.ID == host.Codex && owner == parent {
		delete(request, "controller")
		if len(metadata) == 1 && len(metadata[0]) != 0 && string(metadata[0]) != "null" {
			nativeHome := ""
			if snap.State.Settings != nil {
				nativeHome = snap.State.Settings.Values.Native["codexConfigRoot"]
			}
			controller, err := hostWorkerCodexController(parent, nativeHome, metadata[0])
			if err != nil {
				return projection, err
			}
			request["controller"] = controller
		}
	}
	if owner != parent {
		if descriptor.ID != host.Codex || len(metadata) != 1 {
			return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller cannot be verified")
		}
		if _, started := snap.State.SpawnReceipts[original.ActionID]; started && session == "" {
			return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the original native execution requires observation")
		}
		for _, message := range snap.State.TaskMessages {
			if message.ActionID == original.ActionID && (message.Status == "PENDING" || message.Status == "SENDING") && (message.Identity != "" || message.OriginalActionID == "") {
				return projection, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: original worker messages require their bound native execution")
			}
		}
		nativeHome := ""
		if snap.State.Settings != nil {
			nativeHome = snap.State.Settings.Values.Native["codexConfigRoot"]
		}
		controller, err := hostWorkerCodexController(parent, nativeHome, metadata[0])
		if err != nil {
			return projection, err
		}
		request["controller"] = controller
	}
	if session == "" && descriptor.ID == host.DeepSeek {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return projection, err
		}
		id[6] = (id[6] & 15) | 64
		id[8] = (id[8] & 63) | 128
		session = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	}
	prompt := HostWorkerDispatchPrompt(original, resumeActionID)
	transcript := filepath.Join(directory, "native-session.jsonl")
	var history []byte
	if descriptor.ID == host.Claude {
		transcript = previousSource.Transcript
		prompt = host.ClaudeInput(prompt, session != "")
		if session != "" {
			if _, _, err := previousSource.Observe(); err != nil {
				return projection, err
			}
			history, err = os.ReadFile(previousSource.UsageTranscript)
			if err != nil {
				return projection, err
			}
		}
	}
	ref := host.Invocation{Provider: descriptor.ID, Session: session, Parent: parent, Transcript: transcript, InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt))), UsageTranscript: filepath.Join(directory, "native-events.jsonl")}
	if descriptor.ID == host.Codex {
		ref.Transcript, ref.UsageTranscript, ref.AfterTurn = previousSource.Transcript, "", previousSource.Turn
	}
	request["host"] = ref
	err = f.admission.write(func() error {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return err
		}
		if len(history) != 0 {
			if err := writeFileAtomic(filepath.Join(directory, "native-events.jsonl"), history, 0600); err != nil {
				return err
			}
		}
		body, err := json.Marshal(request)
		if err != nil {
			return err
		}
		return writeFileAtomic(filepath.Join(directory, "native-request.json"), body, 0600)
	})
	projection.Identity = session
	if err != nil {
		return projection, err
	}
	projection.Operation = "start"
	if descriptor.ID == host.Claude || descriptor.ID == host.Codex {
		return projection, nil
	}
	return projection, f.publishHostWorkerReference(session, directory, resumeActionID)
}

// hostWorkerCodexController binds new dispatches to the actual calling turn.
func hostWorkerCodexController(parent, nativeHome string, metadata json.RawMessage) (host.Invocation, error) {
	var controller host.Invocation
	session, err := host.ConversationSession(metadata)
	if err != nil {
		return controller, err
	}
	turn, err := host.ConversationTurn(metadata)
	if err != nil {
		return controller, err
	}
	var call struct{ ItemID, CallID string }
	if err := json.Unmarshal(metadata, &call); err != nil {
		return controller, err
	}
	if parent == "" || session != parent || turn == "" || call.ItemID == "" || call.CallID == "" {
		return controller, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller metadata is incomplete")
	}
	thread, err := host.FindCodexThread(nativeHome, parent)
	if err != nil {
		return controller, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: current native controller is unavailable: %w", err)
	}
	controller = host.Invocation{Provider: host.Codex, Transcript: thread.Path, Session: parent, Parent: thread.ParentThreadID, Turn: turn}
	_, actual, err := controller.Observe()
	if err != nil {
		return host.Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: current native controller cannot be observed: %w", err)
	}
	if actual.State != "running" {
		return host.Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller turn is not running")
	}
	for _, tool := range actual.Tools {
		if tool.Type == "custom_tool_call" && tool.ItemID == call.ItemID {
			return controller, nil
		}
	}
	return host.Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller call is unavailable")
}

// HostWorkerCaller verifies the original native reservation for a hook caller.
// It grants no workspace operation; managed tools still require the live turn.
func HostWorkerCaller(directory, session, parent string) error {
	var payload struct {
		Engine nativeWorkerBinding `json:"engine"`
	}
	body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return err
	}
	f, err := Open(payload.Engine.Root, payload.Engine.RunID)
	if err != nil {
		return err
	}
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	if snap.State.Phase == runtime.PhaseTerminal {
		return fmt.Errorf("native worker run is terminal")
	}
	invocation, err := readNativeWorkerInvocation(f.root, f.runID, directory)
	if err != nil {
		return err
	}
	ref, _, err := f.verifyHostWorker(invocation.request, invocation.material)
	if err != nil && !errors.Is(err, host.ErrInvocationPending) {
		return err
	}
	if ref.Session != session || ref.Parent != parent {
		return fmt.Errorf("hook caller differs from its original native child")
	}
	return nil
}
