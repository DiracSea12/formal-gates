//go:build linux

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

func userTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TCGETS)
	return err == nil
}
