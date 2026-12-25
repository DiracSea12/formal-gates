package installation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/testservice"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestInstallCleanupLeavesSupersededTransactionWhileCreatorRuns(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "registry.json")
	journalPath := installOuterJournalPath(registry)
	journal := outerInstallJournal{RegistryPath: registry, TransactionRoot: filepath.Join(root, "original"), Phase: "committed", Token: "original"}
	if err := persistOuterJournal(journalPath, journal); err != nil {
		t.Fatal(err)
	}
	before := installCleanupChildren(t)
	if err := deferOuterCleanup(journalPath, journal); err != nil {
		t.Fatal(err)
	}
	var helper windows.Handle
	for pid := range installCleanupChildren(t) {
		if !before[pid] {
			var err error
			helper, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if state, _ := windows.WaitForSingleObject(helper, 0); state == uint32(windows.WAIT_TIMEOUT) {
					_ = windows.TerminateProcess(helper, 1)
					_, _ = windows.WaitForSingleObject(helper, 5000)
				}
				_ = windows.CloseHandle(helper)
			})
			break
		}
	}
	if helper == 0 {
		t.Fatal("the active installation transaction did not retain its cleanup helper")
	}
	next := outerInstallJournal{RegistryPath: registry, TransactionRoot: filepath.Join(root, "replacement"), Phase: "committed", Token: "replacement"}
	if err := persistOuterJournal(journalPath, next); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(helper, 5000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("superseded cleanup still waits for the original creator: %d, %v", state, err)
	}
	var status uint32
	if err := windows.GetExitCodeProcess(helper, &status); err != nil || status != 0 {
		t.Fatalf("superseded cleanup exit status: %d, %v", status, err)
	}
	var current outerInstallJournal
	if data, err := os.ReadFile(journalPath); err != nil || json.Unmarshal(data, &current) != nil || current.Token != next.Token {
		t.Fatal("superseded cleanup touched the replacement transaction", err)
	}
}

func installCleanupChildren(t *testing.T) map[uint32]bool {
	t.Helper()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(snapshot)
	var process windows.ProcessEntry32
	process.Size = uint32(unsafe.Sizeof(process))
	children := map[uint32]bool{}
	for err := windows.Process32First(snapshot, &process); err == nil; err = windows.Process32Next(snapshot, &process) {
		if process.ParentProcessID == uint32(os.Getpid()) && strings.EqualFold(windows.UTF16ToString(process.ExeFile[:]), "powershell.exe") {
			children[process.ProcessID] = true
		}
	}
	return children
}

func TestInstallCleanupReleasesLocksWhileOldHostUsesExecutable(t *testing.T) {
	t.Parallel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	launcher := filepath.Join(root, "launcher.exe")
	if err := os.WriteFile(launcher, payload, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("complete new launcher\n")
	if err := os.WriteFile(filepath.Join(root, "candidate"), content, 0o700); err != nil {
		t.Fatal(err)
	}
	child := func(binary, action string) *exec.Cmd {
		command := exec.Command(binary, "-test.run=^TestInstallBinaryPublicationOwnsRunningExecutable$", "-test.timeout=0")
		command.Env = append(os.Environ(), "FORMAL_GATES_INSTALL_BINARY_ACTION="+action, "FORMAL_GATES_INSTALL_BINARY_ROOT="+root)
		return command
	}
	host := child(launcher, "hold")
	var hostErrors bytes.Buffer
	host.Stderr = &hostErrors
	service, input, hostOutput, err := testservice.StartPiped(t, host)
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := bufio.NewReader(hostOutput).ReadString('\n'); err != nil || strings.TrimSpace(ready) != "held" {
		t.Fatalf("old host handshake = %q, %v", ready, err)
	}
	waitForCleanup := observeInstallCleanup(t, root)
	installedOutput, err := child(launcher, "publish").CombinedOutput()
	if err != nil {
		t.Fatalf("captured install caller while old host lives: %v\n%s", err, installedOutput)
	}
	maintainedOutput, err := child(executable, "maintenance").CombinedOutput()
	if err != nil {
		t.Fatalf("captured maintenance caller while old host lives: %v\n%s", err, maintainedOutput)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(installedOutput)), "PASS") {
		t.Fatalf("captured install output: %s", installedOutput)
	}
	registry := filepath.Join(root, "registry.json")
	journalPath := installOuterJournalPath(registry)
	data, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	var current outerInstallJournal
	if err := json.Unmarshal(data, &current); err != nil {
		t.Fatal(err)
	}
	if current.Token != "continued" || current.Phase != "committed" {
		t.Fatalf("old cleanup changed the new transaction: %+v", current)
	}
	if got, err := os.ReadFile(launcher); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("live launcher bytes changed: %v", err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := service.Join(); err != nil {
		t.Fatalf("old host natural exit: %v\n%s", err, hostErrors.Bytes())
	}
	if strings.TrimSpace(string(maintainedOutput)) != "PASS" {
		t.Fatalf("captured maintenance output: %s", maintainedOutput)
	}
	cleanupPaths := []string{journalPath, filepath.Join(root, "transaction"), filepath.Join(root, "continued"), installLockPath(registry), registryLockPath(registry)}
	waitForCleanup(cleanupPaths...)
	for _, path := range cleanupPaths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("completed cleanup retains %s: %v", path, err)
		}
	}
	if paths, err := filepath.Glob(filepath.Join(root, ".formal-gates-binary-*")); err != nil || len(paths) != 0 {
		t.Fatalf("old executable files remain after the host exits: %v, %v", paths, err)
	}
}

func TestInstallCleanupRemovesLongTransactionPaths(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"uninstall", "recovery-continuation"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			launcher := filepath.Join(root, "launcher.exe")
			if err := os.WriteFile(launcher, payload, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "candidate"), []byte("complete new launcher\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			transaction := filepath.Join(root, "transaction")
			longDirectory := transaction
			for len(filepath.Join(longDirectory, "resource.txt")) <= 260 {
				longDirectory = filepath.Join(longDirectory, "installed-package-resources")
			}
			if err := os.MkdirAll(longDirectory, 0o700); err != nil {
				t.Fatal(err)
			}
			longFile := filepath.Join(longDirectory, "resource.txt")
			if err := os.WriteFile(longFile, []byte("transaction snapshot"), 0o600); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(longFile); err != nil || string(data) != "transaction snapshot" {
				t.Fatalf("long transaction file: %q, %v", data, err)
			}
			waitForCleanup := observeInstallCleanup(t, root)
			command := exec.Command(launcher, "-test.run=^TestInstallBinaryPublicationOwnsRunningExecutable$", "-test.timeout=0")
			command.Env = append(os.Environ(), "FORMAL_GATES_INSTALL_BINARY_ACTION="+action)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("running launcher transaction: %v\n%s", err, output)
			}
			registry := filepath.Join(root, "registry.json")
			cleanupPaths := []string{installOuterJournalPath(registry), transaction, longFile, filepath.Join(root, "continued"), installLockPath(registry), registryLockPath(registry)}
			waitForCleanup(cleanupPaths...)
			for _, path := range cleanupPaths {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("completed cleanup retains %s: %v", path, err)
				}
			}
			if remaining, err := filepath.Glob(filepath.Join(root, ".formal-gates-binary-*")); err != nil || len(remaining) != 0 {
				t.Fatalf("transaction executable files remain: %v, %v", remaining, err)
			}
			if action == "uninstall" {
				if _, err := os.Stat(launcher); !os.IsNotExist(err) {
					t.Fatalf("uninstalled launcher remains: %v", err)
				}
			} else if data, err := os.ReadFile(launcher); err != nil || !bytes.Equal(data, payload) {
				t.Fatalf("continued recovery changed launcher bytes: %v", err)
			}
		})
	}
}

// An antivirus scan or a handle that is still closing can hold any file of a
// committed transaction.
func TestCommittedTransactionSurvivesUnfinishedCleanup(t *testing.T) {
	for name, enter := range map[string]func(*testing.T, string) error{
		"start or advance": func(t *testing.T, registry string) error { return ActivateInstallation(registry) },
		"install or uninstall": func(t *testing.T, registry string) error {
			releaseInstall, releaseRegistry, _, err := lockOuterTransaction(registry, "")
			if err == nil {
				releaseRegistry()
				releaseInstall()
			}
			return err
		},
	} {
		for _, held := range []string{filepath.Join("transaction", "backup.md"), filepath.Join("release", "README.md")} {
			t.Run(name+"/"+filepath.Dir(held), func(t *testing.T) {
				root := vcs.CanonicalPath(t.TempDir())
				launcher := filepath.Join(root, NativeBinaryName())
				fixtureLauncherInvocation(t, launcher)
				registry, transaction := filepath.Join(root, "registry.json"), filepath.Join(root, "transaction")
				release, retired := filepath.Join(root, "release"), filepath.Join(root, "retired")
				for _, path := range []string{filepath.Join(transaction, "backup.md"), filepath.Join(release, "README.md"), filepath.Join(retired, "SKILL.md")} {
					installWriteFile(t, path, []byte("original"), 0o600)
				}
				journalPath := installOuterJournalPath(registry)
				journal := outerInstallJournal{Operation: "install", RegistryPath: registry, TransactionRoot: transaction, Phase: "committed", Token: "install", Binary: outerFileSnapshot{Path: launcher}, Staged: []string{retired}, ReleaseToRetire: release}
				if err := persistOuterJournal(journalPath, journal); err != nil {
					t.Fatal(err)
				}
				free := holdWithoutDeleteSharing(t, filepath.Join(root, held))

				err := enter(t, registry)
				reason, readErr := os.ReadFile(filepath.Join(transaction, installCleanupErrorName))
				journalKept := exists(journalPath)
				free()
				if err != nil {
					t.Fatalf("an unremovable file failed the committed transaction: %v", err)
				}
				if !journalKept {
					t.Error("the unfinished cleanup lost its journal")
				}
				if readErr != nil || !strings.Contains(string(reason), filepath.Join(root, filepath.Dir(held))) {
					t.Errorf("the unfinished cleanup did not record its reason: %q %v", reason, readErr)
				}

				if err := enter(t, registry); err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{journalPath, transaction, release, retiredInstallTreePath(release, journal.Token), retired} {
					if exists(path) {
						t.Errorf("the next entry left %s", path)
					}
				}
			})
		}
	}
}

func holdWithoutDeleteSharing(t *testing.T, path string) (free func()) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Fatal(err)
		}
	}
}

func observeInstallCleanup(t *testing.T, root string) func(...string) {
	t.Helper()
	notification, err := windows.FindFirstChangeNotification(root, true, windows.FILE_NOTIFY_CHANGE_FILE_NAME|windows.FILE_NOTIFY_CHANGE_DIR_NAME|windows.FILE_NOTIFY_CHANGE_LAST_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.FindCloseChangeNotification(notification) })
	return func(paths ...string) {
		for {
			complete := true
			journalPath := installOuterJournalPath(filepath.Join(root, "registry.json"))
			if data, err := os.ReadFile(journalPath); err == nil {
				var journal outerInstallJournal
				if err := json.Unmarshal(data, &journal); err != nil {
					t.Fatal(err)
				}
				failure, err := os.ReadFile(filepath.Join(journal.TransactionRoot, installCleanupErrorName))
				// The transaction records why it left the cleanup to the helper; the
				// helper ends only with a PowerShell error record.
				if err == nil && bytes.Contains(failure, []byte("FullyQualifiedErrorId")) {
					t.Fatalf("deferred cleanup: %s", failure)
				}
				if installCleanupObservationPending(err) {
					complete = false
				} else if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			} else if installCleanupObservationPending(err) {
				complete = false
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			for _, path := range paths {
				if _, err := os.Stat(path); err == nil {
					complete = false
				} else if installCleanupObservationPending(err) {
					complete = false
				} else if !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			if complete {
				return
			}
			if event, err := windows.WaitForSingleObject(notification, windows.INFINITE); err != nil || event != windows.WAIT_OBJECT_0 {
				t.Fatalf("cleanup directory notification: %d, %v", event, err)
			}
			if err := windows.FindNextChangeNotification(notification); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func installCleanupObservationPending(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
