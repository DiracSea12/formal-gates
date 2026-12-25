//go:build !windows

package cli

import "os"

func prepareWorkflowTerminalOutput(*os.File) (func() error, error) { return nil, nil }
