package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
)

const stagedPattern = ".atomic-*.tmp"

func IsStagedName(name string) bool {
	matched, _ := filepath.Match(stagedPattern, name)
	return matched
}

// Publish writes a complete file before replacing or exclusively creating path.
func Publish(path string, data []byte, mode os.FileMode, exclusive bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), stagedPattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := Sync(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if !exclusive {
		return publishStaged(tmpName, path)
	}
	if err := os.Link(tmpName, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

// PublishStaged publishes an already complete staging file in the destination directory.
func PublishStaged(source, path string) error {
	file, err := os.OpenFile(source, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(Sync(file), file.Close()); err != nil {
		return err
	}
	return publishStaged(source, path)
}

func publishStaged(source, path string) error {
	if err := Replace(source, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}
