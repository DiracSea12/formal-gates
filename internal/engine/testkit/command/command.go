// Package command supplies invocation fixtures without depending on engine state.
package command

import (
	"runtime"
	"strings"

	"formal-gates/internal/engine/qa"
)

// Invocation decodes a fixture's authored command into its actual arguments.
func Invocation(command string) []string {
	argv, err := qa.CommandInvocation(command)
	if err != nil {
		panic(err)
	}
	return argv
}

// Shell selects an explicit interpreter for a platform's fixture script.
func Shell(posix, powershell string) string {
	if runtime.GOOS == "windows" {
		return `powershell -NoProfile -NonInteractive -Command "$ErrorActionPreference='Stop'; [Console]::InputEncoding=[Text.UTF8Encoding]::new($false); [Console]::OutputEncoding=[Text.UTF8Encoding]::new($false); ` + powershell + `"`
	}
	return "sh -c '" + strings.ReplaceAll(posix, "'", "'\\''") + "'"
}
