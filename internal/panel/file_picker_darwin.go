package panel

import (
	"context"
	"os/exec"
	"strings"
)

func selectProgramFile(ctx context.Context, title string) (string, error) {
	result, err := runFilePicker(ctx, exec.Command("/usr/bin/osascript", "-e", programFileDialogScript, title))
	return strings.TrimSuffix(result, "\n"), err
}

const programFileDialogScript = `
on run argv
 try
  return POSIX path of (choose file with prompt (item 1 of argv) with invisibles)
 on error number -128
  return ""
 end try
end run
`
