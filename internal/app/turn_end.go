package app

import (
	"cmp"
	"encoding/json"
	"slices"

	"formal-gates/internal/host"
)

// TurnEnd is a main conversation about to end its host turn.
type TurnEnd struct {
	Caller     host.Call
	transcript string
	directory  string
	// kept is set when the host has no limit of its own and marks that this
	// turn was already kept going.
	kept bool
}

// ReadTurnEnd reads the hook event the provider declares for an ending turn.
func ReadTurnEnd(payload []byte, provider string) (TurnEnd, bool) {
	descriptor, err := host.Lookup(provider)
	if err != nil || descriptor.Hook.TurnEndEvent == "" {
		return TurnEnd{}, false
	}
	var event any
	if err := json.Unmarshal(trimJSONBOM(payload), &event); err != nil || hookPayloadField(event, "hook_event_name") != descriptor.Hook.TurnEndEvent {
		return TurnEnd{}, false
	}
	turn := TurnEnd{Caller: host.Call{Provider: descriptor.ID}, directory: hookPayloadCwd(event, provider)}
	turn.transcript, turn.Caller.Session = hookOwnerIdentity(event)
	turn.kept = !descriptor.Hook.LimitsTurnEnds && hookPayloadField(event, "stop_hook_active") == "true"
	return turn, true
}

// UnfinishedRuns opens the unfinished workflows that the ending conversation
// controls and its host can still keep going.
func (dependencies Dependencies) UnfinishedRuns(turn TurnEnd) ([]*Application, error) {
	if turn.kept {
		return nil, nil
	}
	scope := activeRunScope(turn.directory, map[string]runScope{})
	var controlled []string
	for _, run := range scope.runs {
		if _, same := sameOwnerIdentity(controllers(run.State), turn.transcript, turn.Caller.Session); same {
			controlled = append(controlled, cmp.Or(run.ControllerParent(), run.RunID))
		}
	}
	slices.Sort(controlled)
	var runs []*Application
	for _, id := range slices.Compact(controlled) {
		f, err := dependencies.Open(scope.root, id)
		if err != nil {
			return nil, err
		}
		runs = append(runs, f)
	}
	return runs, nil
}
