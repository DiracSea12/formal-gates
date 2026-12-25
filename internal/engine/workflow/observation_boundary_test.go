package workflow

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/commandline"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/settings"
)

func TestControlFactRequestsPreserveUnchangedSnapshot(t *testing.T) {
	for _, operation := range []string{"project", "drive", "issue"} {
		t.Run(operation, func(t *testing.T) {
			engine, _, plan, _ := preparedEngine(t)
			snapshot := engine.LoadMustSucceed(t)
			snapshot.State.SliceChild = &SliceChildBinding{MasterRunID: "parent"}
			snapshot.State.ConfigurationFailure = &ConfigurationReadProblem{Detail: "original failure", Revision: snapshot.Revision}
			original, err := EncodeState(snapshot.State)
			if err != nil {
				t.Fatal(err)
			}
			values := Observation{Control: ControlFacts{Sources: ControlSources{Configuration: true, RouteGates: true, Parent: true}}}
			for _, kind := range []FactKind{BoundConfigurationFact, RouteGatesFact, ParentSnapshotFact} {
				work := engine.Engine.Begin(snapshot, values)
				switch operation {
				case "project":
					_, err = work.Project()
				case "drive":
					_, _, _, err = work.DriveStep()
				case "issue":
					_, _, err = work.IssueFromPlan(plan, Admission{Capacity: 1})
				}
				request := work.RequiredFact()
				current, encodeErr := EncodeState(snapshot.State)
				if !errors.Is(err, errFactRequired) || request.Kind != kind || !request.SnapshotUnchanged || encodeErr != nil || !bytes.Equal(original, current) || work.Candidate() != nil {
					t.Fatalf("kind=%v request=%+v changed=%t candidate=%v error=%v encode=%v", kind, request, !bytes.Equal(original, current), work.Candidate(), err, encodeErr)
				}
				switch kind {
				case BoundConfigurationFact:
					if request.Key != snapshot.State.ConfigurationName() {
						t.Fatal("request lost its bound configuration")
					}
					values.Control.Configuration = &ConfigurationRead{Name: request.Key, Value: settings.DefaultConfiguration()}
				case RouteGatesFact:
					values.Control.RouteGates = &RouteGatesRead{}
				case ParentSnapshotFact:
					if request.Key != "parent" {
						t.Fatal("request lost its bound parent")
					}
				}
			}
		})
	}
}

func TestConfigurationReadErrorsPrecedeRouteAndParentRequests(t *testing.T) {
	for _, readErr := range []error{errors.New("configuration read failed"), &ConfigurationUnavailable{Reason: "configuration missing"}} {
		engine, _, _, _ := preparedEngine(t)
		snapshot := engine.LoadMustSucceed(t)
		snapshot.State.SliceChild = &SliceChildBinding{MasterRunID: "parent"}
		work := engine.Engine.Begin(snapshot, Observation{Control: ControlFacts{
			Sources:       ControlSources{Configuration: true, RouteGates: true, Parent: true},
			Configuration: &ConfigurationRead{Name: snapshot.State.ConfigurationName(), Err: readErr},
		}})
		if _, err := work.reconcileConfiguration(snapshot.State, snapshot.Revision+1); err != nil || work.RequiredFact().Kind != 0 {
			t.Fatal("configuration failure requested route or parent", work.RequiredFact(), err)
		}
		var unavailable *ConfigurationUnavailable
		if !errors.As(readErr, &unavailable) && (snapshot.State.ConfigurationFailure == nil || snapshot.State.ConfigurationFailure.Detail != readErr.Error()) {
			t.Fatal("original configuration error was not retained")
		}
	}
}

func TestControlFactRequestsDoNotReuseChangedConfiguration(t *testing.T) {
	for _, operation := range []string{"drive", "issue"} {
		t.Run(operation, func(t *testing.T) {
			engine, _, plan, _ := preparedEngine(t)
			snapshot := engine.LoadMustSucceed(t)
			readErr := errors.New("configuration source failed")
			work := engine.Engine.Begin(snapshot, Observation{Control: ControlFacts{
				Sources:       ControlSources{Configuration: true, RouteGates: true},
				Configuration: &ConfigurationRead{Name: snapshot.State.ConfigurationName(), Err: readErr},
			}})
			var err error
			if operation == "drive" {
				_, _, _, err = work.DriveStep()
			} else {
				_, _, err = work.IssueFromPlan(plan, Admission{Capacity: 1})
			}
			request := work.RequiredFact()
			if request.SnapshotUnchanged || snapshot.State.ConfigurationFailure == nil || snapshot.State.ConfigurationFailure.Detail != readErr.Error() {
				t.Fatal("changed configuration history reused its snapshot", request, snapshot.State.ConfigurationFailure, err)
			}
			if operation == "drive" {
				if err != nil || request.Kind != 0 || work.Candidate() == nil {
					t.Fatal("drive did not commit the initial configuration failure before further projection", request, err)
				}
			} else if !errors.Is(err, errFactRequired) || request.Kind != RouteGatesFact {
				t.Fatal("issuance lost its later route request", request, err)
			}
		})
	}
}

func TestControlFactRequestsRespectWriteAndSettlementBoundaries(t *testing.T) {
	engine, _, plan, _ := preparedEngine(t)
	snapshot := engine.LoadMustSucceed(t)
	snapshot.State.PendingAsks["change"] = PendingAsk{Control: ControlRequestRequirementChange}
	values := Observation{Control: ControlFacts{Sources: ControlSources{Configuration: true, RouteGates: true, Parent: true}}}
	work := engine.Engine.Begin(snapshot, values)
	if _, _, err := work.IssueFromPlan(plan, Admission{}); err == nil || work.RequiredFact().Kind != 0 {
		t.Fatal("issuance crossed its write barrier", work.RequiredFact(), err)
	}
	delete(snapshot.State.PendingAsks, "change")
	snapshot.State.FrontierSettleHeld = true
	work = engine.Engine.Begin(snapshot, values)
	_, _, _, err := work.DriveStep()
	if !errors.Is(err, errFactRequired) || work.RequiredFact().Kind != BoundConfigurationFact || work.RequiredFact().SnapshotUnchanged {
		t.Fatal("settlement used the unchanged first-reconciliation boundary", work.RequiredFact(), err)
	}
}

func TestRouteCatalogueDoesNotRequestParentAuthority(t *testing.T) {
	engine, _, _, _ := preparedEngine(t)
	snapshot := engine.LoadMustSucceed(t)
	snapshot.State.SliceChild = &SliceChildBinding{MasterRunID: "parent"}
	for _, routeErr := range []error{nil, errors.New("route source failed")} {
		work := engine.Engine.Begin(snapshot, Observation{Control: ControlFacts{
			Sources:    ControlSources{RouteGates: true, Parent: true},
			RouteGates: &RouteGatesRead{Gates: []string{settings.BlackboxQAID, "quality", settings.WhiteboxQAID}, Err: routeErr},
		}})
		current, err := work.routeGatesCurrent(snapshot.State, []string{"quality"})
		if !errors.Is(err, routeErr) || current != (routeErr == nil) || work.RequiredFact().Kind != 0 {
			t.Fatalf("route catalogue changed filtering or sampled parent: current=%t request=%+v error=%v", current, work.RequiredFact(), err)
		}
	}
}

func TestNodeContinuationPreviewRequiresInitializedState(t *testing.T) {
	work := (&Engine{}).Begin(Snapshot{}, Observation{})
	_, err := work.NodeContinuationPreview("route")
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeNotInitialized || work.RequiredFact().Kind != 0 {
		t.Fatal("uninitialized preview did not preserve its original rejection", err)
	}
}

// checkSampledCalls repeats a check with the executables that it requests and
// returns the number of evaluations with every program that was looked up.
func checkSampledCalls(batch developmentplan.DevelopmentBatch) (evaluations int, sampled map[string]error, err error) {
	state := &State{}
	sampled = map[string]error{}
	for {
		evaluations++
		work := (&Engine{}).Begin(Snapshot{State: state}, Observation{Executables: sampled})
		err = work.validateDevelopmentCalls(state, "writer", batch, nil)
		request := work.RequiredFact()
		if request.Kind == 0 {
			return evaluations, sampled, err
		}
		for _, program := range request.Programs {
			sampled[program] = commandline.ValidateExecutable(program)
		}
	}
}

// Distinct PATH programs must not multiply complete operation evaluations.
func TestExecutablesAreRequestedTogether(t *testing.T) {
	directory := t.TempDir()
	programs := []string{"verify-alpha", "verify-beta", "verify-gamma", "verify-delta"}
	for _, program := range programs {
		name := program
		if runtime.GOOS == "windows" {
			name += ".cmd"
		}
		if err := os.WriteFile(filepath.Join(directory, name), []byte("exit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, count := range []int{1, len(programs)} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var batch developmentplan.DevelopmentBatch
			for i, program := range programs[:count] {
				batch.Checks = append(batch.Checks, developmentplan.DevelopmentCheck{ID: fmt.Sprint(i), Command: program + " --version"})
			}
			evaluations, sampled, err := checkSampledCalls(batch)
			if err != nil || evaluations != 2 || len(sampled) != count {
				t.Fatalf("programs=%d evaluations=%d observations=%v error=%v", count, evaluations, sampled, err)
			}
			for _, program := range programs[:count] {
				if observed, ok := sampled[program]; !ok || observed != nil {
					t.Fatalf("missing distinct successful observation %q: %v", program, observed)
				}
			}
		})
	}
}

func TestExecutableErrorsKeepCallOrder(t *testing.T) {
	for _, commands := range [][]string{
		{"unavailable-verification-command", "\"unclosed"},
		{"\"unclosed", "unavailable-verification-command"},
		{"./generated-later", "unavailable-verification-command"},
	} {
		t.Run(commands[0], func(t *testing.T) {
			batch := developmentplan.DevelopmentBatch{Checks: []developmentplan.DevelopmentCheck{{ID: "first", Command: commands[0]}, {ID: "second", Command: commands[1]}}}
			_, sampled, err := checkSampledCalls(batch)
			first := "development check first:"
			if strings.HasPrefix(commands[0], "./") {
				first = "development check second:"
			}
			if err == nil || !strings.Contains(err.Error(), first) {
				t.Fatalf("first failing call changed: %v", err)
			}
			if _, looked := sampled["./generated-later"]; looked {
				t.Fatal("explicit generated path was searched on PATH")
			}
			if strings.HasPrefix(commands[0], "\"") && len(sampled) != 0 {
				t.Fatal("invalid first call sampled a later executable")
			}
		})
	}
}
