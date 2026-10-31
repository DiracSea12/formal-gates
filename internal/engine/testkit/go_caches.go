package testkit

import (
	"os"
	"os/exec"
	"strings"
)

// PinGoCaches fixes the Go build and module caches at the locations the
// toolchain uses now. Tests move HOME and LOCALAPPDATA to temporary
// directories, which also moves Go's default caches: every go build inside a
// test would then start from an empty cache and recompile the standard library,
// dozens at once under parallel tests. Re-executed test processes inherit the
// pinned values. Without a go toolchain there is nothing to pin.
func PinGoCaches() {
	if os.Getenv("GOCACHE") != "" && os.Getenv("GOMODCACHE") != "" {
		return
	}
	output, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		return
	}
	caches := strings.Split(strings.TrimSpace(string(output)), "\n")
	for index, key := range []string{"GOCACHE", "GOMODCACHE"} {
		os.Setenv(key, strings.TrimSpace(caches[index]))
	}
}
