package testservice

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
)

// StartPiped provides protocol streams whose lifetime is independent of Cmd.Wait.
// The service owns process cleanup; the fixture owns both ends of each pipe.
// Stderr joins the output stream unless the caller provides its own sink.
func StartPiped(t testing.TB, cmd *exec.Cmd) (*Service, io.WriteCloser, io.ReadCloser, error) {
	t.Helper()
	inputRead, inputWrite, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	outputRead, outputWrite, err := os.Pipe()
	if err != nil {
		inputRead.Close()
		inputWrite.Close()
		return nil, nil, nil, err
	}
	cmd.Stdin, cmd.Stdout = inputRead, outputWrite
	if cmd.Stderr == nil {
		cmd.Stderr = outputWrite
	}
	service, err := Start(cmd)
	inputRead.Close()
	outputWrite.Close()
	if err != nil {
		inputWrite.Close()
		outputRead.Close()
		return nil, nil, nil, err
	}
	t.Cleanup(func() {
		_ = inputWrite.Close()
		_ = service.Stop()
		_ = outputRead.Close()
	})
	return service, inputWrite, outputRead, nil
}

// CombinedOutput owns the command's entire tree until it has exited, including
// failure and deadline paths. Callers register temporary directories first so
// process cleanup completes before testing removes those directories.
func CombinedOutput(t testing.TB, ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	t.Helper()
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	service, err := Start(cmd)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = service.Stop() })
	select {
	case <-service.Done():
		err = service.Join()
	case <-ctx.Done():
		_ = service.Stop()
		err = ctx.Err()
	}
	return output.Bytes(), err
}
