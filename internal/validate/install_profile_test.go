package validate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestGlobalInstallAcceptsSourceInsideProfileTemp(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	profile := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", profile)
	local := filepath.Join(profile, "AppData", "Local")
	t.Setenv("LOCALAPPDATA", local)
	source := filepath.Join(local, "Temp", "formal-gates", "source")
	if err := copyTreeForBackup(copyPackageFixture(t), source); err != nil {
		t.Fatal(err)
	}
	options := InstallOptions{Source: source, Host: "codex", Scope: "global", ReleaseRoot: filepath.Join(local, "formal-gates", "releases", "candidate"), BinaryTarget: filepath.Join(local, "formal-gates", "bin", nativeBinaryName()), Force: true}
	for index := 0; index < 2; index++ {
		report, err := Install(options)
		if err != nil {
			t.Fatalf("profile TEMP installation %d: %v", index, err)
		}
		driver, err := os.ReadFile(filepath.Join(report.Targets[0].TargetPath, "native_worker.js"))
		if err != nil || !bytes.Equal(driver, []byte(CodexWorkerProgram())) {
			t.Fatalf("profile installation lost candidate driver bytes: %v", err)
		}
		if report.Targets[0].DisjointProof["source-project"] != "NOT_APPLICABLE" {
			t.Fatalf("global installation claimed a project destination: %+v", report.Targets[0].DisjointProof)
		}
		document, err := LoadRegistry(report.Registry)
		if err != nil || len(document.Records) != 1 || document.Records[0].ProjectRoot != profile {
			t.Fatalf("global home identity was not preserved: %+v %v", document, err)
		}
		bootstrap := options
		bootstrap.Source, bootstrap.Bootstrap = options.ReleaseRoot, true
		if _, err := Install(bootstrap); err != nil {
			t.Fatalf("profile release bootstrap: %v", err)
		}
	}
}

func TestInstallRejectsSourceInsideDestinationNamespaces(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	profile := t.TempDir()
	t.Setenv("HOME", profile)
	t.Setenv("USERPROFILE", profile)
	fixture := copyPackageFixture(t)
	for _, namespace := range []string{"state", "resource", "release", "target", "project"} {
		t.Run(namespace, func(t *testing.T) {
			project := t.TempDir()
			options := InstallOptions{Host: "codex", Scope: "global", RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(profile, ".local", "bin", nativeBinaryName()), Force: true}
			base := map[string]string{"state": filepath.Join(profile, ".gates"), "resource": filepath.Join(profile, ".formal-gates-resources"), "release": filepath.Join(profile, "releases"), "target": filepath.Join(profile, ".codex", "skills", "formal-gates"), "project": project}[namespace]
			options.Source = filepath.Join(base, "source")
			if namespace == "release" {
				options.ReleaseRoot = base
			}
			if namespace == "project" {
				options.Scope, options.Project = "project", project
			}
			if err := copyTreeForBackup(fixture, options.Source); err != nil {
				t.Fatal(err)
			}
			if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("source was admitted inside %s destination: %v", namespace, err)
			}
			if _, err := os.Stat(options.RegistryPath); !os.IsNotExist(err) {
				t.Fatalf("source overlap rejection changed registry: %v", err)
			}
		})
	}
}
