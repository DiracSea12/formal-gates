//go:build !windows

package testservice

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"formal-gates/internal/processowner"
)

const guardianEnvironment = "FORMAL_GATES_TEST_SERVICE_GUARDIAN"

type request struct {
	Path  string
	Args  []string
	Env   []string
	Dir   string
	Stdin bool
}
type response struct {
	PID   int
	Error string
}

// The guardian alone owns the service. Its stdin is the fixture owner's lifetime
// pipe; the service inherits neither this pipe nor its write end.
func init() {
	if os.Getenv(guardianEnvironment) != "1" {
		return
	}
	os.Unsetenv(guardianEnvironment)
	reply := os.NewFile(3, "service-result")
	// Only the guardian writes replies; the service must not inherit this descriptor.
	syscall.CloseOnExec(int(reply.Fd()))
	var input request
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		os.Exit(1)
	}
	cmd := &exec.Cmd{Path: input.Path, Args: input.Args, Env: input.Env, Dir: input.Dir, Stdout: os.Stdout, Stderr: os.Stderr}
	if input.Stdin {
		cmd.Stdin = os.NewFile(4, "service-input")
		syscall.CloseOnExec(4)
	}
	owned, err := processowner.StartOwnedProcess(cmd)
	if err != nil {
		_ = json.NewEncoder(reply).Encode(response{Error: err.Error()})
		os.Exit(1)
	}
	if err := json.NewEncoder(reply).Encode(response{PID: cmd.Process.Pid}); err != nil {
		_ = owned.Stop()
		os.Exit(1)
	}
	eof := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(eof)
	}()
	select {
	case <-eof:
	case <-owned.Done():
	}
	result := response{}
	if err := owned.Stop(); err != nil {
		result.Error = err.Error()
	}
	_ = json.NewEncoder(reply).Encode(result)
	reply.Close()
	os.Exit(0)
}

func Start(cmd *exec.Cmd) (*Service, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer write.Close()
	guardian := exec.Command(executable)
	guardian.Env = append(os.Environ(), guardianEnvironment+"=1")
	guardian.ExtraFiles = []*os.File{write}
	if cmd.Stdin != nil {
		input, ok := cmd.Stdin.(*os.File)
		if !ok {
			read.Close()
			return nil, fmt.Errorf("test service stdin must be an OS pipe or file")
		}
		guardian.ExtraFiles = append(guardian.ExtraFiles, input)
	}
	guardian.Stdout, guardian.Stderr = cmd.Stdout, cmd.Stderr
	lifetime, err := guardian.StdinPipe()
	if err != nil {
		read.Close()
		return nil, err
	}
	if err := guardian.Start(); err != nil {
		lifetime.Close()
		read.Close()
		return nil, err
	}
	write.Close()
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	err = json.NewEncoder(lifetime).Encode(request{Path: cmd.Path, Args: cmd.Args, Env: env, Dir: cmd.Dir, Stdin: cmd.Stdin != nil})
	var result response
	decoder := json.NewDecoder(read)
	if err == nil {
		err = decoder.Decode(&result)
	}
	if err != nil || result.Error != "" {
		lifetime.Close()
		read.Close()
		waitErr := guardian.Wait()
		return nil, errors.Join(err, waitErr, fmt.Errorf("service startup: %s", result.Error))
	}
	process, err := os.FindProcess(result.PID)
	if err != nil {
		lifetime.Close()
		_ = guardian.Wait()
		read.Close()
		return nil, err
	}
	done := make(chan struct{})
	var exitErr error
	go func() {
		var result response
		decodeErr := decoder.Decode(&result)
		if result.Error != "" {
			exitErr = errors.New(result.Error)
		}
		exitErr = errors.Join(exitErr, decodeErr, guardian.Wait(), read.Close(), process.Release())
		close(done)
	}()
	join := func() error {
		<-done
		return exitErr
	}
	return &Service{Process: process, done: done, join: join, stop: func() error {
		return errors.Join(lifetime.Close(), join())
	}}, nil
}
