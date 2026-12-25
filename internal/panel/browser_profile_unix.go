//go:build !windows

package panel

func browserProfileBusy(error) bool { return false }
