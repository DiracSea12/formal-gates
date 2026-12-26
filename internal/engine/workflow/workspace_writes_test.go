package workflow

import (
	"bytes"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/vcs"
)

func TestWorkspaceWritersSurviveReopenAndPreserveDeveloperOwnership(t *testing.T) {
	t.Parallel()
	e, dir, _, _ := preparedEngine(t)
	root := vcs.CanonicalPath(t.TempDir())
	path := filepath.Join(root, "guide.csv")
	owner := WorkspaceWriter{Session: "owner"}
	developer := WorkspaceWriter{Session: "child", ActionID: "issued", Developer: true}
	for _, writer := range []WorkspaceWriter{owner, developer, owner} {
		if err := e.RecordWorkspaceWrites(writer, []string{path}); err != nil {
			t.Fatal(err)
		}
	}
	original := stateBytesOf(t, dir)
	if err := e.RecordWorkspaceWrites(developer, []string{path}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, stateBytesOf(t, dir)) {
		t.Fatal("repeated hook observation changed durable state")
	}
	reopened, err := newFixtureEngine(mustStore(t, dir), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := reopened.LoadMustSucceed(t)
	if got := snapshot.State.WorkspaceWrites[vcs.CanonicalPath(path)]; !reflect.DeepEqual(got, []WorkspaceWriter{owner, developer}) {
		t.Fatalf("durable writers = %+v", got)
	}
	if got := snapshot.State.WorkspaceRecords(root); len(got) != 0 {
		t.Fatalf("developer document became an independent record: %v", got)
	}
	ownerPath := filepath.Join(root, "owner.go")
	if err := reopened.RecordWorkspaceWrites(owner, []string{ownerPath}); err != nil {
		t.Fatal(err)
	}
	if got := reopened.LoadMustSucceed(t).State.WorkspaceRecords(root); !reflect.DeepEqual(got, []string{"owner.go"}) {
		t.Fatalf("record classification depended on its suffix: %v", got)
	}
}
