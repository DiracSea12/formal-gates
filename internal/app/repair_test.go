package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestRepairStartUsesOriginalIntakeAndRejectsMissingGate(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete-gates", true: "missing-gate"}[missing], func(t *testing.T) {
			root := repairArchiveFixture(t)
			verifiedStartFixture(t, root)
			if missing {
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				configuration, err := StartConfiguration(root, "")
				if err != nil {
					t.Fatal(err)
				}
				_, err = settings.EditConfiguration(root, home, "project", configuration.ConfigurationName, nil, func(value *settings.Configuration) error {
					gates := []string{"complexity-gate"}
					value.Gates = &gates
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			source := filepath.Join(root, "findings.md")
			if err := os.WriteFile(source, []byte("8. Original source and its owner decision.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			preview, err := PrepareRepairRequirement(root, "run-original", []RepairSource{{Path: source, Entry: 8}}, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := IdentifyIntake(&preview.IntakeCandidate); err != nil {
				t.Fatal(err)
			}
			runner := vcs.ExecRunner{}
			for _, args := range [][]string{{"init"}, {"config", "user.name", "Repair test"}, {"config", "user.email", "repair@example.invalid"}, {"add", "requirements.md", "findings.md"}, {"commit", "-m", "Source baseline"}} {
				if out, err := runner.Run(root, "git", args...); err != nil {
					t.Fatalf("git %v: %s %v", args, out, err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "findings.md"), []byte("Original unfinished work must survive."), 0600); err != nil {
				t.Fatal(err)
			}
			options := StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "run-repair", IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "repair-runtime", "sha256:package", fixtureProvider)}
			f, run, err := startWithSelectedIntake(t, options)
			if missing {
				if err == nil || !strings.Contains(err.Error(), "implementation-quality-gate") {
					t.Fatal("missing gate reached execution", err)
				}
				if _, err := os.Stat(filepath.Join(root, EngineNamespace, "run-repair", "state.json")); !os.IsNotExist(err) {
					t.Fatal("rejected repair created state", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			frozen, err := f.confirmedIntake(run)
			if err != nil {
				t.Fatal(err)
			}
			if frozen.Content != preview.Content || frozen.IntakeCandidate.Digest != preview.IntakeCandidate.Digest {
				t.Fatal("startup changed the original repair scope")
			}
			if _, err := f.Drive(); err != nil {
				t.Fatal(err)
			}
			if _, _, err := testDependencies().Start(options); err == nil {
				t.Fatal("duplicate repair startup was accepted")
			}
			if _, err := os.Stat(RepairWorkspace(root, run.RunID)); err != nil {
				t.Fatal("duplicate startup removed the active repair workspace", err)
			}
			data, err := os.ReadFile(filepath.Join(root, "findings.md"))
			if err != nil || string(data) != "Original unfinished work must survive." {
				t.Fatal("repair touched original unfinished progress", err)
			}
			if err := RetireRepairWorkspace(root, run.RunID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func repairArchiveFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, EngineNamespace, "run-original")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(StartRequest{RunID: "run-original", AdmissionTarget: filepath.Join(root, "installed"), InstalledTargetIdentity: "installation", AdmissionGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "request.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRepairArchivesOriginalInstancesAndScopeRevision(t *testing.T) {
	root := repairArchiveFixture(t)
	source := filepath.Join(t.TempDir(), "findings.md")
	original := "1. Other requirement\n\n8. Original requirement\n   Instance: 中文原话。\n   Owner: automate installation and resume.\n\n9. Outside this scope\n"
	if err := os.WriteFile(source, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := PrepareRepairRequirement(root, "run-original", []RepairSource{{Path: source, Entry: 8}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview.Content, "8. Original requirement\n   Instance: 中文原话。\n   Owner: automate installation and resume.") || strings.Contains(preview.Content, "9. Outside") {
		t.Fatal(preview.Content)
	}
	if preview.RequirementDocument == nil || len(preview.RequirementDocument.Requirements) != 1 {
		t.Fatalf("projection=%+v", preview.RequirementDocument)
	}
	if err := validateIntakeClarification(preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	path := preview.IntakeCandidate.RequirementSource
	before, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := PrepareRepairRequirement(root, "run-original", []RepairSource{{Path: source, Entry: 8}}, "")
	if err != nil || repeat.Revision != preview.Revision {
		t.Fatalf("repeat=%s: %v", repeat.Revision, err)
	}
	if err := os.WriteFile(source, []byte(strings.Replace(original, "Original requirement", "Changed requirement", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRepairRequirement(root, "run-original", []RepairSource{{Path: source, Entry: 8}}, ""); err == nil {
		t.Fatal("changed scope did not require revision lineage")
	}
	revised, err := PrepareRepairRequirement(root, "run-original", []RepairSource{{Path: source, Entry: 8}}, path)
	if err != nil {
		t.Fatal(err)
	}
	if revised.Revision == preview.Revision || !strings.Contains(revised.Content, path) {
		t.Fatal("revision lacks original scope reference")
	}
	after, err := os.ReadFile(filepath.Join(root, path))
	if err != nil || string(after) != string(before) {
		t.Fatal("revision replaced original archive", err)
	}
	run := Run{IntakeReceipt: &IntakeReceipt{Confirmation: preview.IntakeCandidate}}
	binding, err := RepairForRun(root, run)
	if err != nil || binding.RunID != "run-original" {
		t.Fatalf("binding=%+v: %v", binding, err)
	}
	if err := os.WriteFile(filepath.Join(root, path), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RepairForRun(root, run); err == nil {
		t.Fatal("changed scope was accepted")
	}
}

func TestRepairRequiresIndependentGatesAndDevelopment(t *testing.T) {
	root := repairArchiveFixture(t)
	source := filepath.Join(root, "source.md")
	if err := os.WriteFile(source, []byte("1. Repair all documented behavior\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := PrepareRepairRequirement(root, "run-original", []RepairSource{{Path: source, Entry: 1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, disabled := range []string{"development", "gate", "repair"} {
		configuration := settings.DefaultConfiguration()
		configuration.FlowSelection = &settings.FlowSelection{Disabled: []string{disabled}}
		if err := validateRepairConfiguration(preview.Content, configuration); err == nil {
			t.Fatal(disabled)
		}
	}
	configuration := settings.DefaultConfiguration()
	gates := []string{"complexity-gate"}
	configuration.Gates = &gates
	if err := validateRepairConfiguration(preview.Content, configuration); err == nil {
		t.Fatal("missing quality gate accepted")
	}
	if err := validateRepairConfiguration(preview.Content, settings.DefaultConfiguration()); err != nil {
		t.Fatal(err)
	}
	if err := validateRepairConfiguration("ordinary requirement", settings.Configuration{FlowSelection: &workflow.FlowSelection{Disabled: []string{"development"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestRepairSourceSelectionRejectsMissingEntries(t *testing.T) {
	selected, err := repairSourceContent([]byte("1. Repair\n```text\n2. Example input\n```\nInstance stays\n2. Other\n"), 1)
	if err != nil || !strings.Contains(string(selected), "Instance stays") || strings.Contains(string(selected), "2. Other") {
		t.Fatalf("source=%s err=%v", selected, err)
	}
	for _, entry := range []int{-1, 2} {
		if _, err := repairSourceContent([]byte("1. Original\n"), entry); err == nil {
			t.Fatal(entry)
		}
	}
	data := []byte("exact\r\nbytes\n")
	selected, err = repairSourceContent(data, 0)
	if err != nil || string(data) != string(selected) {
		t.Fatal("whole document changed", err)
	}
}
