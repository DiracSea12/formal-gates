package vcs

import (
	"os"
	"testing"

	"formal-gates/internal/testservice"
)

func TestP4ServiceLifetime(t *testing.T) {
	testservice.CheckLifetime(t, func(t *testing.T) *os.Process {
		_, runner := p4Fixture(t)
		return runner.server.Process
	})
}
