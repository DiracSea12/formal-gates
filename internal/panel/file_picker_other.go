//go:build !windows && !darwin && !linux

package panel

import (
	"context"
	"fmt"
)

func selectProgramFile(context.Context, string) (string, error) {
	return "", fmt.Errorf("system file picker is unavailable on this platform; enter the complete path")
}
