package panel

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"os"
	"os/exec"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

func selectProgramFile(ctx context.Context, title string) (string, error) {
	encoded := utf16.Encode([]rune(programFileDialogScript))
	script := make([]byte, len(encoded)*2)
	for i, value := range encoded {
		binary.LittleEndian.PutUint16(script[i*2:], value)
	}
	cmd := exec.Command("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-STA", "-EncodedCommand", base64.StdEncoding.EncodeToString(script))
	cmd.Env = append(os.Environ(), "FORMAL_GATES_PICKER_TITLE="+title)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return runFilePicker(ctx, cmd)
}

const programFileDialogScript = `
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
Add-Type -AssemblyName System.Windows.Forms
$dialog = New-Object System.Windows.Forms.OpenFileDialog
$dialog.Title = $env:FORMAL_GATES_PICKER_TITLE
$dialog.CheckFileExists = $true
$dialog.CheckPathExists = $true
$dialog.Multiselect = $false
$dialog.RestoreDirectory = $true
$dialog.Filter = 'All files (*.*)|*.*'
try {
 if ($dialog.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) {
  [Console]::Write($dialog.FileName)
 }
} finally {
 $dialog.Dispose()
}
`
