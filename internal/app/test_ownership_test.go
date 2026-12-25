package app

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestNativeOwnershipRetainsAcceptedSnapshotGraph(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	native := vcs.New(root, nil)
	git := func(args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).Run(root, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "-q")
	git("config", "user.name", "Ownership Fixture")
	git("config", "user.email", "ownership@example.invalid")
	for file, body := range map[string]string{"go.mod": "module ownership\n\ngo 1.22\n", "app.go": "package app\n", "removed_test.go": "package app\nimport \"testing\"\nfunc TestInput(t *testing.T){}\n"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "--all")
	git("commit", "-qm", "Input graph")
	base := git("rev-parse", "HEAD")
	graph, err := workspaceInputOwnership(native.Root())
	if err != nil || !graph["removed_test.go"] || graph["app.go"] {
		t.Fatal("native graph differs from the actual Go inputs", graph, err)
	}
	if err := os.Remove(filepath.Join(root, "removed_test.go")); err != nil {
		t.Fatal(err)
	}
	f := &Application{root: root, vcs: native}
	const action = "original"
	const parametersDigest = "original-call"
	parameters, err := evidenceFields(workflow.CandidateParameters{Stage: "DEVELOPMENT", Base: base})
	if err != nil {
		t.Fatal(err)
	}
	intent := workflow.HostActionIntent{
		ActionID: action, PayloadDigest: parametersDigest,
		Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: parameters},
	}
	for operation, evidence := range map[definition.OperationID]any{
		"op.candidate": workflow.CandidateEvidence{ParametersDigest: parametersDigest, Identity: base, InputOwnership: graph},
		"op.workspace": workflow.WorkspaceEvidence{ParametersDigest: parametersDigest, Resource: workflow.NativeResource{Identity: base}, InputOwnership: graph},
	} {
		values, err := evidenceFields(evidence)
		if err != nil {
			t.Fatal(err)
		}
		for _, status := range []string{workflow.HostActionStatusExecuted, workflow.HostActionStatusUnknown} {
			receipt := workflow.HostActionReceipt{ActionID: action, AdapterOperation: operation, Status: status, PayloadDigest: parametersDigest, AdapterEvidence: &workflow.AdapterEvidence{Values: values}}
			s := &workflow.State{HostActionReceipts: map[string]workflow.HostActionReceipt{action: receipt}}
			if operation == "op.candidate" {
				s.ReconciledEffects = map[string]workflow.ReconciledEffect{action: {Intent: &intent}}
			}
			owned, err := f.ownershipAt(s, base)
			if err != nil || (owned["removed_test.go"] != (status != workflow.HostActionStatusUnknown)) {
				t.Fatalf("ownership from %s %s receipt: %v %v", operation, status, owned, err)
			}
			if status != workflow.HostActionStatusUnknown && !reflect.DeepEqual(owned, graph) {
				t.Fatal("accepted receipt changed the complete native input graph", owned, graph)
			}
			other, err := f.ownershipAt(s, "different-snapshot")
			if err != nil || other["removed_test.go"] {
				t.Fatal("receipt supplied its graph to another snapshot", other, err)
			}
			if operation == "op.workspace" && status == workflow.HostActionStatusExecuted {
				receipt.PayloadDigest = "unrelated-call"
				s.HostActionReceipts[action] = receipt
				if unbound, err := f.ownershipAt(s, base); err != nil || unbound["removed_test.go"] {
					t.Fatal("workspace receipt supplied a graph without its original parameters", unbound, err)
				}
			}
		}
	}
}

func TestReferencedPythonArtifactsPreserveProductionAndImmutableProof(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, variant := range []string{"case", "shared", "production", "unknown", "unassociated", "removed", "renamed", "mode", "unknown-receipt"} {
		t.Run(variant, func(t *testing.T) {
			root := t.TempDir()
			git := func(dir string, args ...string) string {
				t.Helper()
				b, e := (vcs.ExecRunner{}).RunRaw(dir, "git", nil, args...)
				if e != nil {
					t.Fatalf("git %v: %v %s", args, e, b)
				}
				return strings.TrimSpace(string(b))
			}
			git(root, "init", "-q")
			git(root, "config", "user.name", "External Project")
			git(root, "config", "user.email", "external@example.invalid")
			write := func(dir, file, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			write(root, "app.py", "def valid(value):\n    return bool(value)\n")
			write(root, "runtime.json", "enabled")
			git(root, "add", "--all")
			git(root, "commit", "-qm", "External source")
			base := git(root, "rev-parse", "HEAD")
			path := filepath.Join(t.TempDir(), "authoring")
			git(root, "worktree", "add", "--detach", path, base)
			write(path, "test_app.py", "from app import valid\ndef test_valid():\n    assert valid('ok')\n")
			r := workflow.NativeResource{ID: "authoring", Owner: "external", Role: "whitebox-authoring", Path: path, Ref: "refs/formal-gates/external/authoring", Source: base, Identity: base, Status: "READY"}
			git(root, "update-ref", r.Ref, base)
			s := &workflow.State{RunID: "external", NativeResources: map[string]workflow.NativeResource{r.ID: r}, HostActionReceipts: map[string]workflow.HostActionReceipt{}, PendingHostActions: map[string]workflow.HostActionIntent{}}
			f := &Application{root: root, vcs: vcs.New(root, nil), admission: *testAdmission(t, root, "external", "sha256:package", fixtureProvider)}
			p := workflow.CandidateParameters{Stage: "QA_ARTIFACT", WorkspaceID: r.ID, Base: base, Paths: []string{"test_app.py"}, ReviewCases: map[string]string{"valid": "test_app.py::test_valid"}}
			freeze := func(action string) (nativeResult, bool, error) {
				t.Helper()
				values, err := evidenceFields(p)
				if err != nil {
					t.Fatal(err)
				}
				intent := workflow.HostActionIntent{ActionID: action, PayloadDigest: "sha256:" + action, Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: values}}
				s.PendingHostActions[action] = intent
				return f.candidateEvidence(s, intent, true, new(bool))
			}
			if variant == "removed" || variant == "renamed" || variant == "mode" || variant == "unknown-receipt" {
				proof, complete, err := freeze("initial")
				if err != nil || !complete {
					t.Fatalf("normal Python test rejected: %v", err)
				}
				evidence := proof.Candidate
				evidence.GateView = &workflow.GateReviewView{TestOwnedPaths: []string{"test_app.py"}}
				values, err := evidenceFields(evidence)
				if err != nil {
					t.Fatal(err)
				}
				status := workflow.HostActionStatusExecuted
				if variant == "unknown-receipt" {
					status = workflow.HostActionStatusUnknown
				}
				s.HostActionReceipts["initial"] = workflow.HostActionReceipt{ActionID: "initial", AdapterOperation: "op.candidate", PayloadDigest: "sha256:initial", Status: status, AdapterEvidence: &workflow.AdapterEvidence{Values: values}}
				if variant == "unknown-receipt" {
					owned, err := f.ownershipAt(s, evidence.Identity)
					if err != nil || owned["test_app.py"] {
						t.Fatalf("UNKNOWN receipt supplied ownership: %v %v", owned, err)
					}
				}
				p.Base = evidence.Identity
				r.Source, r.Identity = evidence.Identity, evidence.Identity
				s.NativeResources[r.ID] = r
				switch variant {
				case "removed":
					if err := os.Remove(filepath.Join(path, "test_app.py")); err != nil {
						t.Fatal(err)
					}
					p.ReviewCases = nil
				case "renamed":
					if err := os.Rename(filepath.Join(path, "test_app.py"), filepath.Join(path, "verified.py")); err != nil {
						t.Fatal(err)
					}
					p.Paths = []string{"test_app.py", "verified.py"}
					p.ReviewCases = map[string]string{"valid": "verified.py::test_valid"}
				default:
					git(path, "config", "core.filemode", "false")
					git(path, "update-index", "--chmod=+x", "test_app.py")
				}
			}
			if variant == "shared" {
				write(path, "fixture.data", "input")
				p.Paths = append(p.Paths, "fixture.data")
				p.TestFiles = []string{"fixture.data"}
			}
			if variant == "production" {
				write(path, "app.py", "def valid(value):\n    return False\n")
				p.Paths = append(p.Paths, "app.py")
				p.TestFiles = []string{"app.py"}
			}
			if variant == "unknown" {
				write(path, "runtime.json", "disabled")
				p.Paths = append(p.Paths, "runtime.json")
				p.TestFiles = []string{"runtime.json"}
			}
			if variant == "unassociated" {
				write(path, "helper.data", "extra")
				p.Paths = append(p.Paths, "helper.data")
			}
			rejected := variant == "unassociated"
			var before string
			if rejected {
				before = git(path, "write-tree") + git(path, "rev-parse", "HEAD") + git(root, "show-ref", r.Ref)
			}
			proof, complete, err := freeze("artifact")
			if rejected {
				if err == nil || complete || proof.Candidate != nil {
					t.Fatalf("unproved endpoint gained ownership: complete=%v err=%v", complete, err)
				}
				if now := git(path, "write-tree") + git(path, "rev-parse", "HEAD") + git(root, "show-ref", r.Ref); now != before {
					t.Fatal("refusal changed native source/index/ref")
				}
				return
			}
			if err != nil || !complete || proof.Candidate == nil || proof.Candidate.TestOnly || proof.Candidate.ProductionViewEqual || proof.Candidate.GateView != nil {
				t.Fatalf("approved external test transition rejected: complete=%v err=%v", complete, err)
			}
			actual, err := f.vcs.At(path).Changes(p.Base, proof.Candidate.Identity)
			if err != nil || !reflect.DeepEqual(proof.Candidate.Changes, actual) || len(actual) != len(p.Paths) {
				t.Fatalf("native mode/blob transition not retained: %+v %v", proof.Candidate, err)
			}
			original, err := f.vcs.Entry(base, "app.py")
			if err != nil {
				t.Fatal(err)
			}
			production, err := f.vcs.Entry(proof.Candidate.Identity, "app.py")
			if err != nil || variant != "production" && production != original || variant == "production" && production == original {
				t.Fatal("production mode/blob changed", err)
			}
		})
	}
}
