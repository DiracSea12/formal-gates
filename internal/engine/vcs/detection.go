package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Select returns the version control a project uses: the named one, or the one
// whose working copy is rooted at root.
func Select(root, name string, runner Runner) (string, error) {
	if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
		return name, nil
	}
	name, err := Detect(root, runner)
	if err == nil && name == "" {
		err = fmt.Errorf("cannot tell which version control %s uses: it is not the root of a Git or SVN working copy or of the current Perforce client. Use the root of the working copy as the project; for another client, name git, svn or p4 with vcs. A project without version control needs `git init` and a first commit", root)
	}
	return name, err
}

// Detect names the version control whose working copy is rooted at root, the
// only directory VerifyRoot accepts. It returns "" when there is none.
func Detect(root string, runner Runner) (string, error) {
	var found []string
	for _, marker := range []struct{ path, provider string }{{".git", "git"}, {".svn", "svn"}} {
		_, err := os.Stat(filepath.Join(root, marker.path))
		if err == nil {
			found = append(found, marker.provider)
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return "", fmt.Errorf("%s is the root of several working copies (%s). Ask the user which one this work uses and name it with vcs", root, strings.Join(found, ", "))
	case NewNative(root, "p4", runner).p4RootsClient():
		return "p4", nil
	}
	return "", nil
}
