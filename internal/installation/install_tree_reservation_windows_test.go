//go:build windows

package installation

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/atomicfile"

	"golang.org/x/sys/windows"
)

func installTreeWithBinary(t *testing.T, root string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "bin", NativeBinaryName())
	if err := os.WriteFile(binary, []byte("MZ\x00\x00original executable"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a-original-resource.txt"), []byte("original resource"), 0600); err != nil {
		t.Fatal(err)
	}
	return binary
}

// holdInstallBinary opens path as a reader that denies writers until it is
// closed; closing it again in cleanup is harmless.
func holdInstallBinary(t *testing.T, path string) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(held), path)
	t.Cleanup(func() { file.Close() })
	return file
}

func TestInstallTreeReservationPreservesBusyRuntimeAndRejectsNewReaders(t *testing.T) {
	root := t.TempDir()
	binary := installTreeWithBinary(t, root)
	held := holdInstallBinary(t, binary)
	candidates := []stagedInstallTree{{Destination: root}}
	if err := reserveInstallTrees(candidates); err == nil || !strings.Contains(err.Error(), "INSTALL_DEFERRED") || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatal("the original sharing failure was not explicitly deferred", err)
	}
	if content, err := os.ReadFile(filepath.Join(root, "a-original-resource.txt")); err != nil || string(content) != "original resource" {
		t.Fatal("reservation modified the original tree", err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reserveInstallTrees(candidates); err != nil {
		t.Fatal(err)
	}
	defer releaseInstallTrees(candidates)
	if _, err := os.ReadFile(binary); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatal("a new executable reader crossed the held reservation", err)
	}
	releaseInstallTrees(candidates)
	if _, err := os.ReadFile(binary); err != nil {
		t.Fatal("reservation release did not restore normal reads", err)
	}
}

func TestInstallTreeReservationRejectsCurrentProcessImage(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := reserveInstallBinary(executable)
	if reserved != nil {
		reserved.Close()
		t.Fatal("the current running image was reserved")
	}
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatal("the actual loaded image did not report its original sharing restriction", err)
	}
	t.Logf("current loaded image reservation refused without launching or stopping a process: %v", err)
}

func TestInstallTreeReservationKeepsReadOnlyError(t *testing.T) {
	root := t.TempDir()
	binary := installTreeWithBinary(t, root)
	if err := os.Chmod(binary, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(binary, 0600) })
	candidates := []stagedInstallTree{{Destination: root}}
	err := reserveInstallTrees(candidates)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || strings.Contains(err.Error(), "INSTALL_DEFERRED") {
		t.Fatal("read-only permission failure was swallowed as an in-use success or deferral", err)
	}
	if content, err := os.ReadFile(binary); err != nil || string(content) != "MZ\x00\x00original executable" {
		t.Fatal("read-only failure changed the original binary", err)
	}
}

func TestPreparedInstallDeferralDiscardsOnlyPrivateStaging(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "registry.json")
	if err := os.WriteFile(registry, []byte("original registry identity"), 0600); err != nil {
		t.Fatal(err)
	}
	unlock, err := acquireInstallLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	unlockRegistry, err := acquireRegistryLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockRegistry()
	transaction := filepath.Join(root, "transaction")
	if err := os.Mkdir(transaction, 0700); err != nil {
		t.Fatal(err)
	}
	journal := outerInstallJournal{Operation: "install", RegistryPath: registry, TransactionRoot: transaction, Phase: "prepared", Token: "original-install"}
	var candidates []stagedInstallTree
	for _, name := range []string{"release", "target"} {
		target := filepath.Join(root, name)
		binary := installTreeWithBinary(t, target)
		stage := filepath.Join(root, ".formal-gates-stage-"+name)
		installTreeWithBinary(t, stage)
		retired := retiredInstallTreePath(target, journal.Token)
		candidates = append(candidates, stagedInstallTree{Destination: target, Temp: stage, Retired: retired})
		journal.Staged = append(journal.Staged, stage, retired, retired+".exe")
		if name == "target" {
			holdInstallBinary(t, binary)
		}
	}
	path := installOuterJournalPath(registry)
	if err := persistOuterJournal(path, journal); err != nil {
		t.Fatal(err)
	}
	if err := reserveInstallTrees(candidates); err == nil || !strings.Contains(err.Error(), "INSTALL_DEFERRED") {
		t.Fatal("busy second runtime did not defer all switching", err)
	}
	if err := discardPreparedInstall(path, journal); err != nil {
		t.Fatal("deferral attempted destructive rollback", err)
	}
	releaseInstallTrees(candidates)
	for _, candidate := range candidates {
		if body, err := os.ReadFile(filepath.Join(candidate.Destination, "a-original-resource.txt")); err != nil || string(body) != "original resource" {
			t.Fatal("deferral changed a dependency", err)
		}
		if body, err := os.ReadFile(filepath.Join(candidate.Destination, "bin", NativeBinaryName())); err != nil || string(body) != "MZ\x00\x00original executable" {
			t.Fatal("deferral changed an executable", err)
		}
		if exists(candidate.Temp) || exists(candidate.Retired) {
			t.Fatal("deferral kept private staging or moved an original tree")
		}
	}
	if body, err := os.ReadFile(registry); err != nil || string(body) != "original registry identity" {
		t.Fatal("deferral changed the original registry", err)
	}
	if exists(path) || exists(transaction) {
		t.Fatal("safe deferral left an unrecoverable transaction")
	}
}

func TestInstallTreeSwitchAndRecoveryKeepOriginalTransactionBoundary(t *testing.T) {
	for _, existed := range []bool{false, true} {
		for _, boundary := range []string{"intent", "prepared", "binary-retired", "tree-retired", "switched", "registry-committed", "committed"} {
			if !existed && (boundary == "tree-retired" || boundary == "binary-retired") {
				continue
			}
			t.Run(map[bool]string{false: "fresh", true: "upgrade"}[existed]+"/"+boundary, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "target")
				if existed {
					installTreeWithBinary(t, target)
				}
				registry := filepath.Join(root, "registry.json")
				if err := os.WriteFile(registry, []byte("original registry identity"), 0600); err != nil {
					t.Fatal(err)
				}
				unlock, err := acquireInstallLock(registry)
				if err != nil {
					t.Fatal(err)
				}
				unlockRegistry, err := acquireRegistryLock(registry)
				if err != nil {
					unlock()
					t.Fatal(err)
				}
				releaseTransaction := func() {
					if unlockRegistry != nil {
						unlockRegistry()
						unlockRegistry = nil
						unlock()
					}
				}
				defer releaseTransaction()
				transaction := filepath.Join(root, "transaction")
				tree, err := snapshotInstallTree(target, filepath.Join(transaction, "runtime"))
				if err != nil {
					t.Fatal(err)
				}
				registrySnapshot, err := snapshotOuterFile(registry, filepath.Join(transaction, "registry.before"))
				if err != nil {
					t.Fatal(err)
				}
				stage := filepath.Join(root, ".formal-gates-stage-runtime")
				newBinary := installTreeWithBinary(t, stage)
				if err := os.WriteFile(newBinary, []byte("MZ\x00\x00new executable"), 0600); err != nil {
					t.Fatal(err)
				}
				journal := outerInstallJournal{Operation: "install", RegistryPath: registry, TransactionRoot: transaction, Phase: "prepared", Token: "original-install", Registry: registrySnapshot, Targets: []outerTargetSnapshot{{Tree: outerTreeFromBackup(tree)}}}
				retired := retiredInstallTreePath(target, journal.Token)
				journal.Staged = []string{stage, retired, retired + ".exe"}
				candidates := []stagedInstallTree{{Destination: target, Temp: stage, Retired: retired}}
				path := installOuterJournalPath(registry)
				if boundary == "intent" {
					journal.Phase = "intent"
					journal.Staged = []string{stage}
				}
				if err := persistOuterJournal(path, journal); err != nil {
					t.Fatal(err)
				}
				if err := reserveInstallTrees(candidates); err != nil {
					t.Fatal(err)
				}
				defer releaseInstallTrees(candidates)
				if boundary != "intent" && boundary != "prepared" {
					if boundary == "tree-retired" || boundary == "binary-retired" {
						t.Setenv("FORMAL_GATES_INSTALL_FAULT", boundary)
					}
					err := switchPreparedInstallTree(&candidates[0], true)
					if boundary == "tree-retired" || boundary == "binary-retired" {
						if err == nil || !strings.Contains(err.Error(), boundary) {
							t.Fatal("the actual rename boundary was not interrupted", err)
						}
						t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
					} else if err != nil {
						t.Fatal(err)
					}
					if boundary != "tree-retired" && boundary != "binary-retired" {
						journal.Phase = boundary
						if boundary == "registry-committed" || boundary == "committed" {
							if err := os.WriteFile(registry, []byte("new registry identity"), 0600); err != nil {
								t.Fatal(err)
							}
						}
						if err := persistOuterJournal(path, journal); err != nil {
							t.Fatal(err)
						}
					}
				}
				releaseInstallTrees(candidates)
				releaseTransaction()
				reconcileInstallForTest(t, registry)
				if boundary == "committed" {
					if body, err := os.ReadFile(filepath.Join(target, "bin", NativeBinaryName())); err != nil || string(body) != "MZ\x00\x00new executable" {
						t.Fatal("committed recovery restored obsolete bytes", err)
					}
					if body, err := os.ReadFile(registry); err != nil || string(body) != "new registry identity" {
						t.Fatal("committed recovery changed the registry", err)
					}
				} else {
					if body, err := os.ReadFile(registry); err != nil || string(body) != "original registry identity" {
						t.Fatal("rollback lost the original registry identity", err)
					}
					if existed {
						if body, err := os.ReadFile(filepath.Join(target, "bin", NativeBinaryName())); err != nil || string(body) != "MZ\x00\x00original executable" {
							t.Fatal("rollback lost original executable bytes", err)
						}
						if body, err := os.ReadFile(filepath.Join(target, "a-original-resource.txt")); err != nil || string(body) != "original resource" {
							t.Fatal("rollback lost original dependency bytes", err)
						}
					} else if exists(target) {
						t.Fatal("rollback kept an uncommitted fresh target")
					}
				}
				if exists(path) || exists(transaction) || exists(stage) || exists(retired) || exists(retired+".exe") {
					t.Fatal("completed recovery left owned transaction artifacts")
				}
				reconcileInstallForTest(t, registry)
			})
		}
	}
}

func TestInstallTreeCleanupKeepsAnUnremovablePackageComplete(t *testing.T) {
	root := t.TempDir()
	retired := filepath.Join(root, "retired")
	binary := installTreeWithBinary(t, retired)
	if err := os.Remove(binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(binary, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binary, "unexpected.txt"), []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	journal := outerInstallJournal{Operation: "install", RegistryPath: filepath.Join(root, "registry"), TransactionRoot: filepath.Join(root, "transaction"), Phase: "committed", Token: "install", Staged: []string{retired}}
	path := installOuterJournalPath(journal.RegistryPath)
	if err := persistOuterJournal(path, journal); err != nil {
		t.Fatal(err)
	}
	if err := cleanupOuterJournal(path, journal, true); err != nil {
		t.Fatal("unfinished cleanup failed the committed transaction", err)
	}
	reason, err := os.ReadFile(filepath.Join(journal.TransactionRoot, installCleanupErrorName))
	if err != nil || !strings.Contains(string(reason), windows.ERROR_DIR_NOT_EMPTY.Error()) {
		t.Fatalf("the cleanup error was not recorded: %q %v", reason, err)
	}
	if content, readErr := os.ReadFile(filepath.Join(retired, "a-original-resource.txt")); readErr != nil || !bytes.Equal(content, []byte("original resource")) {
		t.Fatal("cleanup partly deleted the package", readErr)
	}
	if !exists(path) {
		t.Fatal("cleanup dropped its journal while the package remains")
	}
}

func TestInstallTreeRepeatedPublicationKeepsOnlyCurrentTarget(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	registry := filepath.Join(root, "registry.json")
	if err := os.WriteFile(registry, []byte("original registry identity"), 0600); err != nil {
		t.Fatal(err)
	}
	unlock, err := acquireInstallLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	unlockRegistry, err := acquireRegistryLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockRegistry()
	for _, token := range []string{"first-install", "repeated-install"} {
		stage := filepath.Join(root, ".formal-gates-stage-"+token)
		installTreeWithBinary(t, stage)
		retired := retiredInstallTreePath(target, token)
		journal := outerInstallJournal{Operation: "install", RegistryPath: registry, TransactionRoot: filepath.Join(root, token), Phase: "prepared", Token: token, Staged: []string{stage, retired, retired + ".exe"}}
		if err := os.Mkdir(journal.TransactionRoot, 0700); err != nil {
			t.Fatal(err)
		}
		path := installOuterJournalPath(registry)
		if err := persistOuterJournal(path, journal); err != nil {
			t.Fatal(err)
		}
		candidates := []stagedInstallTree{{Destination: target, Temp: stage, Retired: retired}}
		if err := reserveInstallTrees(candidates); err != nil {
			t.Fatal(err)
		}
		if err := switchPreparedInstallTree(&candidates[0], true); err != nil {
			releaseInstallTrees(candidates)
			t.Fatal(err)
		}
		releaseInstallTrees(candidates)
		journal.Phase = "committed"
		if err := persistOuterJournal(path, journal); err != nil {
			t.Fatal(err)
		}
		if err := cleanupOuterJournal(path, journal, true); err != nil {
			t.Fatal(err)
		}
		if exists(path) || exists(stage) || exists(retired) || exists(retired+".exe") || exists(journal.TransactionRoot) {
			t.Fatal("repeated publication kept obsolete transaction paths")
		}
		if body, err := os.ReadFile(filepath.Join(target, "bin", NativeBinaryName())); err != nil || string(body) != "MZ\x00\x00original executable" {
			t.Fatal("repeat did not publish exact current bytes", err)
		}
	}
}

func TestInstallTreeRetirementCollisionPreservesUnownedSibling(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	installTreeWithBinary(t, target)
	stage := filepath.Join(root, "stage")
	installTreeWithBinary(t, stage)
	retired := filepath.Join(root, "user-owned")
	if err := os.Mkdir(retired, 0700); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(retired, "notes.txt")
	if err := os.WriteFile(user, []byte("keep user bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	candidates := []stagedInstallTree{{Destination: target, Temp: stage, Retired: retired}}
	if err := reserveInstallTrees(candidates); err != nil {
		t.Fatal(err)
	}
	err := switchPreparedInstallTree(&candidates[0], true)
	releaseInstallTrees(candidates)
	if err == nil {
		t.Fatal("an existing sibling was claimed as transaction-owned")
	}
	if body, err := os.ReadFile(user); err != nil || string(body) != "keep user bytes" {
		t.Fatal("retirement overwrote a user-owned sibling", err)
	}
	if body, err := os.ReadFile(filepath.Join(target, "bin", NativeBinaryName())); err != nil || string(body) != "MZ\x00\x00original executable" {
		t.Fatal("collision changed the original target", err)
	}
}

func TestInstallDirectoryReservationPreservesExecutable(t *testing.T) {
	root := t.TempDir()
	binary := installTreeWithBinary(t, root)
	name, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(held)
	candidates := []stagedInstallTree{{Destination: root}}
	defer releaseInstallTrees(candidates)
	if err := reserveInstallTrees(candidates); err == nil || !strings.Contains(err.Error(), "INSTALL_DEFERRED") {
		t.Fatal("live directory was not deferred", err)
	}
	if body, err := os.ReadFile(binary); err != nil || string(body) != "MZ\x00\x00original executable" {
		t.Fatal("directory deferral retired executable", err)
	}
}

func TestInstallUpgradeWaitsForReaders(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		t.Run(map[bool]string{false: "released", true: "cancelled"}[cancelWait], func(t *testing.T) {
			root := t.TempDir()
			binary := installTreeWithBinary(t, root)
			held := holdInstallBinary(t, binary)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			candidates := []stagedInstallTree{{Destination: root}}
			defer releaseInstallTrees(candidates)
			done := make(chan error, 1)
			go func() { done <- waitForInstallTrees(InstallOptions{Context: ctx, UpgradeRuns: true}, candidates, nil) }()
			select {
			case err := <-done:
				t.Fatal("did not wait for reader", err)
			case <-time.After(50 * time.Millisecond):
			}
			if cancelWait {
				cancel()
			} else if err := held.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if cancelWait && !errors.Is(err, context.Canceled) || !cancelWait && err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("reader release did not finish wait")
			}
			releaseInstallTrees(candidates)
			if body, err := os.ReadFile(binary); err != nil || string(body) != "MZ\x00\x00original executable" {
				t.Fatal("wait modified original", err)
			}
		})
	}
}

func TestInstallRecoveryRestoresRetiredBinaryInHeldDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "runtime")
	binary := installTreeWithBinary(t, target)
	backup, err := snapshotInstallTree(target, filepath.Join(root, "backup"))
	if err != nil {
		t.Fatal(err)
	}
	retired := retiredInstallTreePath(target, "install")
	name, err := windows.UTF16PtrFromString(target)
	if err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(held)
	if err := os.Rename(binary, retired+".exe"); err != nil {
		t.Fatal(err)
	}
	snapshot := outerTreeFromBackup(backup)
	journal := outerInstallJournal{Operation: "install", Phase: "prepared", Token: "install", RegistryPath: filepath.Join(root, "registry.json"), Targets: []outerTargetSnapshot{{Tree: snapshot}}, Staged: []string{retired, retired + ".exe"}}
	if err := restoreOuterTree(installOuterJournalPath(journal.RegistryPath), &journal, snapshot); err != nil {
		t.Fatal("binary-retirement recovery tried to replace a live directory", err)
	}
	if body, err := os.ReadFile(binary); err != nil || string(body) != "MZ\x00\x00original executable" {
		t.Fatal("original executable missing", err)
	}
	if exists(retired + ".exe") {
		t.Fatal("recovery kept the retired binary")
	}
}

func TestInstallRollbackWaitsForReaderOfInstalledTree(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	target := filepath.Join(root, "runtime")
	binary := installTreeWithBinary(t, target)
	backup, err := snapshotInstallTree(target, filepath.Join(root, "backup"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("MZ\x00\x00failed candidate"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Shares deletion as a scanner does: the open file still blocks its directory.
	reader, err := atomicfile.OpenRead(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := os.Rename(target, target+"-moved"); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatal("an open file did not block its directory", err)
	}
	snapshot := outerTreeFromBackup(backup)
	journal := outerInstallJournal{Phase: "switched", Token: "install", RegistryPath: filepath.Join(root, "registry.json")}
	done := make(chan error, 1)
	go func() { done <- restoreOuterTree(installOuterJournalPath(journal.RegistryPath), &journal, snapshot) }()
	select {
	case err := <-done:
		t.Fatal("rollback did not wait for the reader", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(binary); err != nil || string(body) != "MZ\x00\x00original executable" {
		t.Fatal("rollback did not restore the original package", string(body), err)
	}
}
