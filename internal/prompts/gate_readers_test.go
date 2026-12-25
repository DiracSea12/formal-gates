package prompts

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGateSourceReadersOverlapAndExcludeEditors(t *testing.T) {
	packageRoot, project, otherProject, home := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, other := range []struct{ name, root string }{{"same-project", project}, {"different-projects", otherProject}} {
		t.Run(other.name, func(t *testing.T) {
			first, err := ReadLockGateFiles(packageRoot, project, home)
			if err != nil {
				t.Fatal(err)
			}
			defer first()
			alias := other.root
			if runtime.GOOS == "windows" {
				alias = strings.ToUpper(alias)
			}
			type result struct {
				release func()
				err     error
			}
			second := make(chan result, 1)
			go func() {
				release, err := ReadLockGateFiles(packageRoot, alias, home)
				second <- result{release, err}
			}()
			var releaseSecond func()
			select {
			case acquired := <-second:
				if acquired.err != nil {
					t.Fatal(acquired.err)
				}
				releaseSecond = acquired.release
			case <-time.After(5 * time.Second):
				go func() {
					if acquired := <-second; acquired.release != nil {
						acquired.release()
					}
				}()
				t.Fatal("independent gate readers could not overlap")
			}
			defer releaseSecond()
			editor := make(chan result, 1)
			go func() {
				release, err := LockGateFiles(packageRoot, project, home)
				editor <- result{release, err}
			}()
			for _, release := range []func(){first, releaseSecond} {
				select {
				case acquired := <-editor:
					if acquired.release != nil {
						acquired.release()
					}
					t.Fatalf("editor overlapped a gate reader: %v", acquired.err)
				case <-time.After(50 * time.Millisecond):
				}
				release()
			}
			select {
			case acquired := <-editor:
				if acquired.err != nil {
					t.Fatal(acquired.err)
				}
				acquired.release()
			case <-time.After(5 * time.Second):
				t.Fatal("editor did not resume after all gate readers released")
			}
		})
	}
}
