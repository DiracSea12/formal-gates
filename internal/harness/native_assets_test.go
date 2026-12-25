package harness

// Native transports consume the exact script bytes admitted by the public
// installer. These tests run the current source CLI and the installed credential
// helper with an isolated store; they do not start a host or a model.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"formal-gates/internal/installation"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

// nativeInstallSource builds an installable package from the current source and
// returns it with the program it carries.
func nativeInstallSource(t *testing.T) (source, candidate string) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the source package")
	}
	repository := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	candidate = supervisorBinary(t)
	receipt, err := installation.PackageReceipt(repository)
	if err != nil {
		t.Fatal(err)
	}
	source = t.TempDir()
	for _, entry := range receipt.Entries {
		rel := filepath.FromSlash(entry.Path)
		data, err := os.ReadFile(filepath.Join(repository, rel))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(source, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, os.FileMode(entry.Mode)); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "bin", installation.NativeBinaryName()), data, 0o700); err != nil {
		t.Fatal(err)
	}
	return source, candidate
}

// An installation registers the control service in its host's configuration. A
// host that already knows the task tools' name drops the session's own server.
func TestInstallationsLeaveTheTaskToolServerNameFree(t *testing.T) {
	source, _ := nativeInstallSource(t)
	for _, descriptor := range host.All() {
		for _, key := range descriptor.ConfigurationKeys {
			t.Setenv(key, "")
		}
	}
	for _, name := range host.InstallableNames() {
		t.Run(name, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			for _, key := range []string{"HOME", "USERPROFILE"} {
				t.Setenv(key, home)
			}
			for _, key := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
				t.Setenv(key, filepath.Join(home, "config"))
			}
			for _, scope := range []string{"global", "project"} {
				options := installation.InstallOptions{Source: source, Host: name, Scope: scope,
					BinaryTarget: filepath.Join(home, "bin", installation.NativeBinaryName()), Force: true}
				if scope == "project" {
					options.Project = project
				}
				if _, err := installation.Install(options); err != nil {
					t.Fatal(err)
				}
			}
			for _, root := range []string{home, project} {
				if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
					if err == nil && entry.IsDir() && entry.Name() == "internal" {
						return filepath.SkipDir // the package's own source
					}
					if err != nil || !entry.Type().IsRegular() || entry.Name() == installation.NativeBinaryName() || filepath.Ext(path) == ".md" {
						return err
					}
					body, err := os.ReadFile(path)
					if bytes.Contains(body, []byte(taskToolServer)) {
						t.Errorf("%s names the task tool server %s", path, taskToolServer)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestInstalledNativeHostScripts(t *testing.T) {
	t.Parallel()
	source, candidate := nativeInstallSource(t)
	name := installation.NativeBinaryName()
	data, err := os.ReadFile(candidate)
	if err != nil {
		t.Fatal(err)
	}
	sourceReceipt, err := installation.PackageReceipt(source)
	if err != nil {
		t.Fatal(err)
	}
	assets := make(map[string][]byte)
	for _, name := range []string{"native_dsh.mjs", "zcode_credential.mjs", "native_workbuddy.mjs"} {
		rel := "internal/harness/" + name
		assets[rel], err = os.ReadFile(filepath.Join(source, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{"dsh", "zcode"} {
		for _, scope := range []string{"global", "project"} {
			t.Run(host+"/"+scope, func(t *testing.T) {
				t.Parallel()
				home, project := t.TempDir(), t.TempDir()
				launcher := filepath.Join(home, ".local", "bin", name)
				if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
					t.Fatal(err)
				}
				// Unix launchers reuse the completed build without a writable copy.
				if runtime.GOOS == "windows" {
					if err := os.WriteFile(launcher, data, 0o700); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Link(candidate, launcher); err != nil {
					t.Fatal(err)
				}
				run := func(binary string, args ...string) []byte {
					t.Helper()
					cmd := exec.Command(binary, args...)
					cmd.Dir = project
					cmd.Env = testkit.HostFilteredEnvironment(os.Environ(), "HOME="+home, "USERPROFILE="+home, "DSH_HOME="+filepath.Join(home, ".dsh"))
					output, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("installed command %v: %v\n%s", args, err, output)
					}
					return output
				}
				args := []string{"install", "--source", source, "--host", host, "--scope", scope,
					"--binary-target", launcher, "--force", "--skip-hooks"}
				if scope == "project" {
					args = append(args, "--project", project)
				}
				// A release-root install stages the whole release package, while
				// each host target keeps only the declared runtime inventory.
				if host == "dsh" && scope == "project" {
					release := filepath.Join(t.TempDir(), "release")
					args = append(args, "--release-root", release)
				}
				run(launcher, args...)
				run(launcher, args...)
				if host == "dsh" && scope == "project" {
					args[2] = args[len(args)-1]
				}
				bootstrapSource, err := installation.PackageReceipt(args[2])
				if err != nil {
					t.Fatal(err)
				}
				run(launcher, append(args, "--bootstrap")...)
				registryPath := filepath.Join(home, ".formal-gates", "registry.json")
				registry, err := installation.LoadRegistry(registryPath)
				if err != nil || len(registry.Records) != 1 {
					t.Fatalf("actual registry: %+v err=%v", registry, err)
				}
				record := registry.Records[0]
				if record.PackageDigest != sourceReceipt.Digest || record.Host != host || record.Scope != scope {
					t.Fatalf("registered source or host identity differs: %+v", record)
				}
				target := filepath.FromSlash(record.Target)
				job := t.TempDir()
				if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), map[string]any{"package_root": target}); err != nil {
					t.Fatal(err)
				}
				helper, err := zcodeCredentialHelperPath(job)
				if err != nil || helper != filepath.Join(target, "internal", "harness", zcodeCredentialHelper) {
					t.Fatal("credential helper lost the admitted package", helper, err)
				}
				run(filepath.Join(target, "bin", name), "package", "validate", "--root", target)
				installed, err := installation.PackageReceipt(target, source)
				if err != nil || installed.Digest != record.InstalledDigest {
					t.Fatalf("installed receipt does not bind registered target: %+v err=%v", installed, err)
				}
				bootstrap, err := os.ReadFile(registryPath + ".bootstrap.json")
				if err != nil {
					t.Fatal(err)
				}
				var admitted installation.BootstrapReceipt
				if err := json.Unmarshal(bootstrap, &admitted); err != nil || !admitted.Accepted ||
					admitted.PackageDigest != bootstrapSource.Digest || len(admitted.Records) != 1 ||
					admitted.Records[0].ID != record.ID || admitted.Records[0].PackageDigest != record.PackageDigest ||
					admitted.Records[0].InstalledDigest != record.InstalledDigest {
					t.Fatalf("bootstrap did not admit installed identity: %+v err=%v", admitted, err)
				}
				artifact, err := os.ReadFile(registryPath + ".install.json")
				if err != nil {
					t.Fatal(err)
				}
				var installReceipt installation.InstallReport
				if err := json.Unmarshal(artifact, &installReceipt); err != nil || len(installReceipt.Targets) != 1 ||
					installReceipt.PackageDigest != record.PackageDigest || filepath.FromSlash(installReceipt.Targets[0].TargetPath) != record.Target ||
					installReceipt.Targets[0].InstalledDigest != record.InstalledDigest || installReceipt.Targets[0].Smoke != "PASS" {
					t.Fatalf("install artifact does not bind registered target: %+v err=%v", installReceipt, err)
				}
				for rel, want := range assets {
					path := filepath.Join(target, filepath.FromSlash(rel))
					got, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("installed script differs from source %s: %v", rel, err)
					}
					digest := sha256.Sum256(want)
					for _, inventory := range []struct {
						name    string
						entries []installation.PackageEntry
					}{
						{"installed", installed.Entries},
						{"install artifact", installReceipt.Targets[0].Manifest},
					} {
						found := false
						for _, entry := range inventory.entries {
							if entry.Path == rel {
								found = true
								if entry.SHA256 != hex.EncodeToString(digest[:]) || entry.Size != int64(len(want)) {
									t.Fatalf("%s script receipt differs: %+v", inventory.name, entry)
								}
							}
						}
						if !found {
							t.Fatalf("%s receipt omits %s", inventory.name, rel)
						}
					}
					t.Logf("target=%s asset=%s sha256=%x bytes=%d", target, rel, digest, len(got))
				}
				for _, entry := range installed.Entries {
					if strings.HasPrefix(entry.Path, "runtime/") && assets[entry.Path] == nil {
						t.Fatalf("host target includes undeclared runtime payload %s", entry.Path)
					}
				}
				t.Run("credential-store", func(t *testing.T) {
					node, err := exec.LookPath("node")
					if err != nil {
						t.Skip("node is not available; script execution requires the host's Node runtime")
					}
					store := filepath.Join(t.TempDir(), "credentials.json")
					if err := os.WriteFile(store, []byte(`{"account-provider:alpha:identity":"local","account-provider:beta:identity":"local","account-provider:coding-plan:alpha:account:local:api-key":"credential-alpha","account-provider:coding-plan:beta:account:local:api-key":"credential-beta"}`), 0o600); err != nil {
						t.Fatal(err)
					}
					for _, provider := range []string{"alpha", "beta", "absent"} {
						format, err := json.Marshal([]string{zcodeAccountKeyPrefix, zcodeAccountKeyInfix, zcodeAccountKeySuffix, zcodeAccountIdentityPrefix, zcodeAccountIdentitySuffix, filepath.Join(filepath.Dir(store), zcodeSettingFile)})
						if err != nil {
							t.Fatal(err)
						}
						output, err := exec.Command(node, helper, provider, store, "", "", "", string(format)).CombinedOutput()
						if provider == "absent" {
							exit, ok := err.(*exec.ExitError)
							if !ok || exit.ExitCode() != 3 || len(output) != 0 {
								t.Fatalf("absent provider was not refused: err=%v output=%q", err, output)
							}
						} else {
							var credential struct {
								Secret    string `json:"secret"`
								ExpiresAt int64  `json:"expiresAt"`
							}
							if err != nil || json.Unmarshal(output, &credential) != nil || credential.Secret != "credential-"+provider || credential.ExpiresAt != 0 {
								t.Fatalf("installed helper did not return exact requested provider %s credential: %v", provider, err)
							}
						}
					}
				})
			})
		}
	}
}

func nativeTestPackage(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"native_dsh.mjs", "native_workbuddy.mjs", zcodeCredentialHelper} {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "internal", "harness", name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func nativeTestPackageRequest(t *testing.T, directory string) string {
	t.Helper()
	path := filepath.Join(directory, "native-request.json")
	request, err := readJSONFile(path)
	if os.IsNotExist(err) {
		request = map[string]any{}
	} else if err != nil {
		t.Fatal(err)
	}
	root := nativeTestPackage(t)
	request.(map[string]any)["package_root"] = root
	if err := writeAtomicJSON(path, request); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestNativeAssetsUseIssuedPackage(t *testing.T) {
	directory := t.TempDir()
	root := nativeTestPackageRequest(t, directory)
	dsh, err := dshPluginPath(directory)
	if err != nil || dsh != filepath.Join(root, "internal", "harness", "native_dsh.mjs") {
		t.Fatal("DSH package asset", dsh, err)
	}
	launch, err := workbuddyRuntimeLaunch(map[string]any{"archive": "host-archive", "executable": "host-runtime"}, directory)
	if err != nil || launch["script"] != filepath.Join(root, "internal", "harness", "native_workbuddy.mjs") || launch["executable"] != "host-runtime" {
		t.Fatal("WorkBuddy package asset", launch, err)
	}
	helper, err := zcodeCredentialHelperPath(directory)
	if err != nil || helper != filepath.Join(root, "internal", "harness", zcodeCredentialHelper) {
		t.Fatal("ZCode package asset", helper, err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nativePackageRoot(directory); err == nil {
		t.Fatal("missing package root fell back to the process executable")
	}
}
