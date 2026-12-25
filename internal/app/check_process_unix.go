//go:build !windows

package app

import "syscall"

func checkSupervisorAttributes() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
