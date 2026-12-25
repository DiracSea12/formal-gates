package app

import (
	"os"
	"testing"

	"formal-gates/internal/testservice"
)

func TestNativeProviderP4ServiceLifetime(t *testing.T) {
	requireEndToEnd(t)
	testservice.CheckLifetime(t, func(t *testing.T) *os.Process {
		_, _, runner := nativeProviderFixture(t, "p4")
		return runner.server.Process
	})
}
