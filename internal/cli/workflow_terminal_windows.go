package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

func prepareWorkflowTerminalOutput(output *os.File) (func() error, error) {
	handle := windows.Handle(output.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return nil, err
	}
	editor := mode | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if editor == mode {
		return nil, nil
	}
	if err := windows.SetConsoleMode(handle, editor); err != nil {
		return nil, err
	}
	return func() error { return windows.SetConsoleMode(handle, mode) }, nil
}
