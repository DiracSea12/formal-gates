// Package coordination holds this repository's path-lock primitive: a
// cross-process lock adjudicated by the kernel on each opener's own
// descriptor (flock on POSIX, LockFile ranges on Windows). A holder
// that dies has its lock released by the kernel, and a leftover lock file
// never blocks a new acquirer. Acquisition verifies the descriptor still names
// the canonical path; owners can retire that path after their business ends.
package coordination

import (
	"fmt"
	"os"
	"path/filepath"
)

// AcquireRun serializes creation of a run ID at the repository root.
func AcquireRun(root, runID string) (func(), error) {
	path := runLockPath(root, runID)
	unlock, err := AcquirePath(path, "run start")
	if err != nil {
		return nil, fmt.Errorf("run %q already exists or is being started: %w", runID, err)
	}
	return unlock, nil
}

// AcquireRunWaiting 获取与 AcquireRun 同一锁对象的独占锁，持锁冲突时等待。
// 调用者在锁内按持久事实执行串行化操作。
func AcquireRunWaiting(root, runID string) (func(), error) {
	return AcquirePathWaiting(runLockPath(root, runID), "run start")
}

// AcquirePath acquires an exclusive, cross-process lock at path and returns
// the release function. Releasing ends the kernel lock and closes its descriptor;
// a holder that exits without releasing is freed by the kernel, so recovery needs
// no staleness rules. Ordinary release preserves the lock file.
func AcquirePath(path, description string) (func(), error) {
	return acquirePathLock(path, description, lockFile, true)
}

// AcquirePathInDirectory locks a path within a directory that must already exist.
func AcquirePathInDirectory(path, description string) (func(), error) {
	return acquirePathLockInDirectory(filepath.Clean(path), description, lockFile, true)
}

// LockHeldError 表示路径锁被其他持有者占用（不可抢占）。Operation 是
// 申请方的用途描述（如 install/uninstall、registry、run start）。
type LockHeldError struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
}

func (e *LockHeldError) Error() string {
	return fmt.Sprintf("%s lock is held: %s", e.Operation, e.Path)
}

// AcquirePathWaiting 获取与 AcquirePath 同一路径、同一内核对象的独占锁，但
// 持锁冲突时等待而不是立即失败（flock 阻塞模式／LockFileEx 去掉
// FAIL_IMMEDIATELY）。持有者死亡由内核释放，等待者随之取得锁。用于需要互斥
// 而不是快速失败的临界段（owner 区间协调：并行启动的扫描＋标记段必须串行闭
// 合，不能把并发竞争当失败上抛）。
func AcquirePathWaiting(path, description string) (func(), error) {
	return acquirePathLock(path, description, lockFileBlocking, true)
}

// AcquirePathSharedWaiting holds a shared cross-process lock. Readers can
// overlap, while exclusive acquisition waits for every reader to release.
func AcquirePathSharedWaiting(path, description string) (func(), error) {
	return acquirePathLock(path, description, lockFileSharedBlocking, true)
}

// AcquireExistingPathWaiting acquires the same kernel lock without creating
// a directory or file. Its admitted creation owner establishes the lock file.
func AcquireExistingPathWaiting(path, description string) (func(), error) {
	return acquirePathLock(path, description, lockFileBlocking, false)
}

// RetirePath removes a lock path while its caller still holds that canonical
// lock and has finished all protected business. Waiting openers recheck the
// path before entering business.
func RetirePath(path string) error {
	return retirePath(filepath.Clean(path))
}

// acquirePathLock shares acquisition and release across creation and existing
// callers. File contents participate in no locking decision, so every opener
// requests read access only and a read-only lock file still admits shared and
// exclusive holders.
func acquirePathLock(path, description string, lock func(*os.File) error, create bool) (func(), error) {
	path = filepath.Clean(path)
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	return acquirePathLockInDirectory(path, description, lock, create)
}

func acquirePathLockInDirectory(path, description string, lock func(*os.File) error, create bool) (func(), error) {
	for {
		f, err := openLockFile(path, create)
		if err != nil {
			return nil, err
		}
		lockErr := lock(f)
		if lockErr != nil {
			_ = f.Close()
			if isLockHeld(lockErr) {
				return nil, &LockHeldError{Operation: description, Path: path}
			}
			return nil, lockErr
		}
		opened, err := f.Stat()
		if err != nil {
			releaseLockFile(f)
			return nil, err
		}
		current, err := os.Stat(path)
		if err == nil && os.SameFile(opened, current) {
			return func() { releaseLockFile(f) }, nil
		}
		releaseLockFile(f)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
}

func runLockPath(root, runID string) string {
	return filepath.Join(root, ".gates", "run-locks", runID+".lock")
}
