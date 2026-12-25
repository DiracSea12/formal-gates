package installation

import (
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func TestMain(m *testing.M) {
	testkit.IsolateHostEnvironment()
	os.Exit(testkit.RunWithIsolatedHome(m.Run))
}

func reconcileInstallForTest(t *testing.T, registry string) {
	t.Helper()
	unlock, unlockRegistry, _, err := lockOuterTransaction(registry, "")
	if err != nil {
		t.Fatal(err)
	}
	unlockRegistry()
	unlock()
}

func validateDependencies() app.Dependencies {
	return app.Dependencies{
		ResolveInstallation: ResolveRunInstallation,
		NativeConfigRoot:    harness.NativeConfigRoot,
		NativeStartVerifier: harness.VerifyNativeStart,
		NativeJobAlive:      harness.NativeJobAlive,
	}
}

func useTestWorkingDirectory(t *testing.T, directory string) {
	t.Helper()
	original, err := os.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(directory); err != nil {
		_ = original.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := original.Chdir(); err != nil {
			t.Errorf("restore test working directory: %v", err)
		}
		if err := original.Close(); err != nil {
			t.Errorf("close saved test working directory: %v", err)
		}
	})
}

func testRequirementDocument(requirement string) string {
	return "## 需求点\n\n### REQ-001：Test requirement\n\n#### 要求\n\n" + requirement + "\n\n#### 验收条件\n\n- AC-001：The test requirement is satisfied.\n\n#### 来源\n\nTest fixture.\n"
}

func engineAdmissionFixture(t *testing.T, root, packageDigest, recordID string) *app.Admission {
	t.Helper()
	registryPath, target, generation, lease, token := testkit.Installation(t, root, recordID, packageDigest, host.Claude)
	return &app.Admission{RegistryPath: registryPath, Target: target, Root: root, Provider: host.Claude,
		PackageDigest: packageDigest, InstalledTargetIdentity: recordID, Generation: generation, Lease: lease, Token: token}
}

// Unit tests select the same invocation identity accepted by the production
// launcher owner. Native subprocess coverage supplies its actual executable.
func fixtureLauncherInvocation(t testing.TB, path string) {
	t.Helper()
	original := os.Args[0]
	os.Args[0] = path
	t.Cleanup(func() { os.Args[0] = original })
}

// Workflow fixtures invoke the launcher named by their committed installation.
// Missing or mismatched records remain visible to the normal admission checks.
func fixtureRegisteredInvocation(registry, target, recordID string) func() {
	original := os.Args[0]
	if document, err := LoadRegistry(registry); err == nil {
		for _, record := range document.Records {
			if recordID != "" && record.ID != recordID || target != "" && vcs.CanonicalPath(record.Target) != vcs.CanonicalPath(target) {
				continue
			}
			os.Args[0] = record.LauncherPath
			break
		}
	}
	return func() { os.Args[0] = original }
}

// admitRegisteredPackage admits one registered installation by the checks a new
// run makes: its active record, then the content the record binds.
func admitRegisteredPackage(registry, recordID string) error {
	admission, err := resolveEngineAdmissionBinding("", "", recordID, false, "", registry)
	if err != nil {
		return err
	}
	return admission.VerifyPackage()
}

func writeInstalledHookFixture(target installTarget, source PackageReceiptReport) (bool, error) {
	files, err := installHookPayload(target, source, PackageReceiptReport{}, nil, false)
	if err != nil {
		return false, err
	}
	for path, body := range files {
		destination := filepath.Join(target.targetPath, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			return false, err
		}
		if err := os.WriteFile(destination, body, hostDriverFileMode); err != nil {
			return false, err
		}
	}
	return configureHookConfig(target, target.hookConfig)
}

// prepareInstalledRuntimeFixture lays out target as an installation through
// launcher leaves it: the runtime package copy plus the host hook files the
// installer writes, with the driver taken from the source package receipt.
func prepareInstalledRuntimeFixture(t *testing.T, source string, target installTarget, launcher string) {
	t.Helper()
	if err := os.RemoveAll(target.targetPath); err != nil {
		t.Fatal(err)
	}
	receipt, err := PackageReceipt(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := copyInstallPackageFiles(source, target.targetPath, receipt.Entries); err != nil {
		t.Fatal(err)
	}
	if target.hookConfig == "" {
		return
	}
	target.launcherPath = stableLauncherPath(launcher)
	if _, err := writeInstalledHookFixture(target, receipt); err != nil {
		t.Fatal(err)
	}
}
