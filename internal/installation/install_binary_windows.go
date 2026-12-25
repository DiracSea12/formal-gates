//go:build windows

package installation

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"unicode/utf16"

	"formal-gates/internal/atomicfile"

	"golang.org/x/sys/windows"
)

func replaceInstallBinary(completed, target, retired string) error {
	// Keep the mapped image linked while replacing the stable directory entry.
	if err := os.Link(target, retired); err != nil && !os.IsNotExist(err) {
		if !os.IsExist(err) {
			return err
		}
		original, originalErr := os.Lstat(target)
		retained, retainedErr := os.Lstat(retired)
		if originalErr != nil || retainedErr != nil || !os.SameFile(original, retained) {
			return err
		}
	}
	return atomicfile.Replace(completed, target)
}

func retireInstallBinary(path, retired string) error {
	err := os.Rename(path, retired)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Directory deletion access detects live working-directory handles before any
// executable is retired. The binary reservation prevents new runtime readers.
func reserveInstallDirectory(path string) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "reserve installed directory", Path: path, Err: err}
	}
	return windows.CloseHandle(handle)
}

func reserveInstallBinary(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil, nil
	}
	if err != nil {
		return nil, &os.PathError{Op: "reserve installed executable", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func installBinaryInUse(path string, err error) bool {
	name, nameErr := windows.UTF16PtrFromString(path)
	if nameErr != nil {
		return false
	}
	attributes, attributeErr := windows.GetFileAttributes(name)
	if attributeErr != nil || attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		return false
	}
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

func deferOuterCleanup(path string, journal outerInstallJournal) error {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		return err
	}
	request, err := json.Marshal(map[string]any{
		"journal": path, "token": journal.Token, "pid": os.Getpid(),
		"error":   filepath.Join(journal.TransactionRoot, installCleanupErrorName),
		"created": strconv.FormatUint(uint64(created.HighDateTime)<<32|uint64(created.LowDateTime), 10),
		"locks":   []string{installLockPath(journal.RegistryPath), registryLockPath(journal.RegistryPath)},
	})
	if err != nil {
		return err
	}
	script := "$request = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" + base64.StdEncoding.EncodeToString(request) + "')) | ConvertFrom-Json\n" + installCleanupScript
	encoded := utf16.Encode([]rune(script))
	bytes := make([]byte, len(encoded)*2)
	for index, value := range encoded {
		binary.LittleEndian.PutUint16(bytes[index*2:], value)
	}
	command := exec.Command("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(bytes))
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

const installCleanupErrorName = "cleanup.error.log"

const installCleanupScript = `
$ErrorActionPreference = 'Stop'
function ConvertTo-NativePath([string]$path) {
  $path = $path.Replace('/', '\')
  if ($path.StartsWith('\\?\')) {
    return $path
  }
  if ($path.StartsWith('\\')) {
    return '\\?\UNC\' + $path.Substring(2)
  }
  return '\\?\' + $path
}
$request.journal = ConvertTo-NativePath $request.journal
$request.error = ConvertTo-NativePath $request.error
$request.locks = @(foreach ($path in $request.locks) {
  ConvertTo-NativePath $path
})
function Get-Cause($failure) {
  $cause = $failure.Exception
  while ($cause.InnerException) {
    $cause = $cause.InnerException
  }
  return $cause
}
function Get-Journal {
  try {
    $file = [IO.File]::Open($request.journal, [IO.FileMode]::Open, [IO.FileAccess]::Read, ([IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete))
  } catch {
    $cause = Get-Cause $_
    if ($cause -is [IO.FileNotFoundException] -or $cause -is [IO.DirectoryNotFoundException]) {
      return $null
    }
    throw
  }
  $reader = [IO.StreamReader]::new($file)
  try {
    $current = $reader.ReadToEnd() | ConvertFrom-Json
  } finally {
    $reader.Dispose()
  }
  if ([string]$current.token -cne [string]$request.token -or $current.phase -cne 'committed') {
    return $null
  }
  return $current
}
try {
  if (-not (Get-Journal)) {
    exit 0
  }
  $creator = [Diagnostics.Process]::GetProcessById($request.pid)
  try {
    if ($creator.StartTime.ToFileTimeUtc().ToString() -ceq $request.created) {
      while (-not $creator.WaitForExit(250)) {
        if (-not (Get-Journal)) {
          exit 0
        }
      }
    }
  } finally {
    $creator.Dispose()
  }
} catch {
  if (-not ((Get-Cause $_) -is [ArgumentException])) {
    throw
  }
}
while ($true) {
  $held = [Collections.Generic.List[IO.FileStream]]::new()
  $retiring = [Collections.Generic.List[IDisposable]]::new()
  $busy = $false
  try {
    if (-not (Get-Journal)) {
      exit 0
    }
    foreach ($path in $request.locks) {
      try {
        $file = [IO.File]::Open($path, [IO.FileMode]::Open, [IO.FileAccess]::Read, ([IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete))
      }
      catch {
        if (-not (Get-Journal)) {
          exit 0
        }
        throw
      }
      $held.Add($file)
      try {
        $file.Lock(0, 1)
      }
      catch {
        if (((Get-Cause $_).HResult -band 65535) -ne 33) {
          throw
        }
        $busy = $true
        break
      }
    }
    if ($busy) {
      continue
    }
    $journal = Get-Journal
    if (-not $journal) {
      exit 0
    }
    $journal.transactionRoot = ConvertTo-NativePath $journal.transactionRoot
    $journal.registryPath = ConvertTo-NativePath $journal.registryPath
    foreach ($path in $journal.staged) {
      $path = ConvertTo-NativePath $path
      if ([IO.Directory]::Exists($path)) {
        $binary = [IO.Path]::Combine($path, 'bin', 'formal-gates.exe')
        try {
          [IO.File]::Delete($binary)
        }
        catch {
          $code = (Get-Cause $_).HResult -band 65535
          if (($code -ne 5 -and $code -ne 32) -or (([IO.File]::GetAttributes($binary) -band [IO.FileAttributes]::ReadOnly) -ne 0)) {
            throw
          }
          $busy = $true
          continue
        }
        [IO.Directory]::Delete($path, $true)
        continue
      }
      try {
        [IO.File]::Delete($path)
      }
      catch {
        $code = (Get-Cause $_).HResult -band 65535
        if (($code -ne 5 -and $code -ne 32) -or (([IO.File]::GetAttributes($path) -band [IO.FileAttributes]::ReadOnly) -ne 0)) {
          throw
        }
        $busy = $true
      }
    }
    if (-not $busy) {
      if ([IO.Directory]::Exists($journal.transactionRoot)) {
        [IO.Directory]::Delete($journal.transactionRoot, $true)
      }
      $unused = -not [IO.File]::Exists($journal.registryPath)
      if (-not $unused) {
        $registry = [IO.File]::ReadAllText($journal.registryPath) | ConvertFrom-Json
        $unused = @($registry.records).Count -eq 0
      }
      if ($unused) {
        Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using Microsoft.Win32.SafeHandles;
public static class InstallLock {
  [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
  static extern SafeFileHandle CreateFileW(string path, uint access, uint share, IntPtr security, uint mode, uint attributes, IntPtr template);
  [DllImport("kernel32.dll", SetLastError = true)]
  static extern bool SetFileInformationByHandle(SafeFileHandle handle, uint kind, ref uint flags, uint size);
  public static SafeFileHandle PrepareRetire(string path) {
    var file = CreateFileW(path, 0x10000, 7, IntPtr.Zero, 3, 0x80, IntPtr.Zero);
    if (file.IsInvalid) {
      throw new Win32Exception(Marshal.GetLastWin32Error());
    }
    uint flags = 3;
    if (SetFileInformationByHandle(file, 21, ref flags, 4)) {
      return file;
    }
    int error = Marshal.GetLastWin32Error();
    file.Dispose();
    throw new Win32Exception(error);
  }
}
'@
        foreach ($path in $request.locks) {
          $retiring.Add([InstallLock]::PrepareRetire($path))
        }
      }
      [IO.File]::Delete($request.journal)
      exit 0
    }
  } catch {
    $failure = $_
    [IO.Directory]::CreateDirectory([IO.Path]::GetDirectoryName($request.error)) | Out-Null
    [IO.File]::WriteAllText($request.error, ($failure | Out-String))
    exit 1
  } finally {
    foreach ($file in $retiring) {
      $file.Dispose()
    }
    foreach ($file in $held) {
      $file.Dispose()
    }
    if ($busy) {
      Start-Sleep -Milliseconds 250
    }
  }
}
`
