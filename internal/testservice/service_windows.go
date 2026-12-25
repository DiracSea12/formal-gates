package testservice

import (
	"os/exec"

	"formal-gates/internal/processowner"
)

func Start(cmd *exec.Cmd) (*Service, error) {
	owned, err := processowner.StartOwnedProcess(cmd)
	if err != nil {
		return nil, err
	}
	return &Service{Process: cmd.Process, stop: owned.Stop, done: owned.Done(), join: owned.Join}, nil
}
