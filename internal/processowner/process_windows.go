//go:build windows

package processowner

import (
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

// outputWaitDelay is unlimited: every process that inherits the output of an
// owned child belongs to its job and ends with it.
const outputWaitDelay time.Duration = 0

func Attributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// Owned children enter their job before running. When the command exits, the
// job stops its descendants and Cmd.Wait drains their inherited output handles.
func StartChild(cmd *exec.Cmd, owned bool) (settle func() error, err error) {
	if !owned {
		return nil, cmd.Start()
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	members, err := announceMembers(job)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	// KILL_ON_JOB_CLOSE makes the kernel stop the whole tree when the last
	// job handle dies with the owner process, so an orphaned panel service or
	// browser cannot outlive its owner.
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = windows.CloseHandle(members)
		_ = windows.CloseHandle(job)
		return nil, err
	}
	var process windows.Handle
	defer func() {
		if err != nil {
			err = errors.Join(err, stopOwnedJob(job, members))
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			if process != 0 {
				err = errors.Join(err, windows.CloseHandle(process))
			}
			err = errors.Join(err, windows.CloseHandle(members), windows.CloseHandle(job))
		}
	}()
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	process, err = windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return nil, err
	}
	if err = windows.AssignProcessToJobObject(job, process); err != nil {
		return nil, err
	}
	if err = resumeChild(uint32(cmd.Process.Pid)); err != nil {
		return nil, err
	}
	finished := make(chan error, 1)
	go func() {
		_, waitErr := windows.WaitForSingleObject(process, windows.INFINITE)
		finished <- errors.Join(waitErr, stopOwnedJob(job, members))
	}()
	return func() error {
		return errors.Join(<-finished, windows.CloseHandle(process), windows.CloseHandle(members), windows.CloseHandle(job))
	}, nil
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// announceMembers returns the completion port on which the job announces its
// processes.
func announceMembers(job windows.Handle) (windows.Handle, error) {
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		return 0, err
	}
	// JOBOBJECT_ASSOCIATE_COMPLETION_PORT
	association := struct {
		key  uintptr
		port windows.Handle
	}{port: port}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectAssociateCompletionPortInformation, uintptr(unsafe.Pointer(&association)), uint32(unsafe.Sizeof(association))); err != nil {
		return 0, errors.Join(err, windows.CloseHandle(port))
	}
	return port, nil
}

// stopOwnedJob ends every job member and returns once all of them have exited,
// so that their files and output handles are free. The members come from their
// announcements: the job's own list drops the processes of an inner job as soon
// as that job is terminated, before they have exited. A process is announced
// after its creator, whose exit is awaited first, so that no member is left to
// create another one when the announcements end.
func stopOwnedJob(job, members windows.Handle) error {
	const newProcess = 6 // JOB_OBJECT_MSG_NEW_PROCESS
	for {
		var message uint32
		var key, pid uintptr // The process ID takes the place of the OVERLAPPED pointer.
		err := windows.GetQueuedCompletionStatus(members, &message, &key, (**windows.Overlapped)(unsafe.Pointer(&pid)), 0)
		if errors.Is(err, windows.WAIT_TIMEOUT) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read owned job members: %w", err)
		}
		if message != newProcess {
			continue
		}
		if err := stopJobProcess(job, uint32(pid)); err != nil {
			return err
		}
	}
}

// stopJobProcess waits without a limit once the system accepted the termination:
// the member then exits in the time that the machine needs. Only a refusal,
// after which the member would not end, is a failure.
func stopJobProcess(job windows.Handle, pid uint32) (err error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	// An exited member gives its process ID free, also to a process of another
	// owner that refuses to be opened.
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open owned job member %d: %w", pid, err)
	}
	defer func() { err = errors.Join(err, windows.CloseHandle(process)) }()
	var member int32
	if ok, _, callErr := isProcessInJob.Call(uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&member))); ok == 0 {
		return fmt.Errorf("verify owned job member %d: %w", pid, callErr)
	}
	if member == 0 {
		return nil
	}
	// The handle carries the right to terminate, so a denied request means that
	// the member is already exiting.
	if err := windows.TerminateProcess(process, 1); err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return fmt.Errorf("terminate owned job member %d: %w", pid, err)
	}
	if _, err := windows.WaitForSingleObject(process, windows.INFINITE); err != nil {
		return fmt.Errorf("wait for owned job member %d: %w", pid, err)
	}
	return nil
}

func resumeChild(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	thread := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &thread); err == nil; err = windows.Thread32Next(snapshot, &thread) {
		if thread.OwnerProcessID != pid {
			continue
		}
		handle, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, thread.ThreadID)
		if err != nil {
			return err
		}
		_, err = windows.ResumeThread(handle)
		return errors.Join(err, windows.CloseHandle(handle))
	}
	return fmt.Errorf("supervised child has no primary thread: %w", err)
}
