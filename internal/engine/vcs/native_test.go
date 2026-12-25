package vcs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/testservice"
)

func nativeFixtureDirectory(t *testing.T) string {
	t.Helper()
	if evidence := os.Getenv("NATIVE_VCS_EVIDENCE"); evidence != "" {
		path, err := os.MkdirTemp(evidence, strings.ReplaceAll(t.Name(), "/", "-")+"-")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("native fixture: %s", path)
		return path
	}
	return t.TempDir()
}

type nativeTestRunner struct {
	server             *testservice.Service
	port, user, client string
	p4env              []string
	log                *os.File
	lost               string
	didLose            bool
}

func (r *nativeTestRunner) Run(dir, command string, args ...string) (string, error) {
	body, err := r.RunRaw(dir, command, nil, args...)
	return strings.TrimSpace(string(body)), err
}
func (r *nativeTestRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	if command == "p4" {
		prefix := []string{"-p", r.port, "-u", r.user}
		hasClient := false
		for _, arg := range args {
			hasClient = hasClient || arg == "-c"
		}
		if !hasClient && r.client != "" {
			prefix = append(prefix, "-c", r.client)
		}
		args = append(prefix, args...)
	}
	start := time.Now()
	var body []byte
	var err error
	if command == "p4" {
		absolute, pathErr := filepath.Abs(dir)
		if pathErr != nil {
			return nil, pathErr
		}
		cmd := exec.Command(command, append([]string{"-d", absolute}, args...)...)
		cmd.Dir, cmd.Stdin = dir, bytes.NewReader(input)
		cmd.Env = append(r.p4env, "P4PORT="+r.port)
		body, err = cmd.Output()
		if err != nil {
			detail := err.Error()
			if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) != 0 {
				detail = strings.TrimSpace(string(exit.Stderr))
			}
			err = fmt.Errorf("%s: cwd=%q argv=%q: %s", command, dir, cmd.Args, detail)
		}
	} else {
		body, err = (ExecRunner{}).RunRaw(dir, command, input, args...)
	}
	if r.log != nil {
		fmt.Fprintf(r.log, "%s %q stdin=%q elapsed=%s error=%v\nstdout=%q\n", command, args, input, time.Since(start), err, body)
	}
	if err == nil && r.lost != "" && !r.didLose {
		for _, arg := range args {
			if arg == r.lost {
				r.didLose = true
				return nil, fmt.Errorf("fixture lost the completed native response")
			}
		}
	}
	return body, err
}
func nativeCommand(t *testing.T, r Runner, dir, command string, args ...string) string {
	t.Helper()
	out, err := r.Run(dir, command, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func nativeFixtureLog(t *testing.T) *os.File {
	t.Helper()
	directory := os.Getenv("NATIVE_VCS_EVIDENCE")
	if directory == "" {
		directory = nativeFixtureDirectory(t)
	}
	file, err := os.Create(filepath.Join(directory, strings.ReplaceAll(t.Name(), "/", "-")+".native-commands.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("native commands: %s", file.Name())
	t.Cleanup(func() { file.Close() })
	return file
}
func svnWriteLink(t *testing.T, path, target string) {
	t.Helper()
	var err error
	if runtime.GOOS == "windows" {
		err = os.WriteFile(path, []byte("link "+target), 0644)
	} else {
		err = os.Symlink(target, path)
	}
	if err != nil {
		t.Fatal(err)
	}
}
func svnFixture(t *testing.T) (*Provider, *nativeTestRunner) {
	t.Helper()
	for _, tool := range []string{"svn", "svnadmin"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	root := nativeFixtureDirectory(t)
	repo := filepath.Join(root, "repository")
	wc := filepath.Join(root, "main")
	runner := &nativeTestRunner{log: nativeFixtureLog(t)}
	nativeCommand(t, runner, root, "svnadmin", "create", repo)
	repositoryURL := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(repo), "/")}).String()
	nativeCommand(t, runner, root, "svn", "mkdir", repositoryURL+"/trunk", repositoryURL+"/branches", "-m", "fixture roots")
	nativeCommand(t, runner, root, "svn", "checkout", repositoryURL+"/trunk", wc)
	if err := os.MkdirAll(filepath.Join(wc, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wc, "body.txt"), []byte(" leading\ntrailing\n\n"), 0644); err != nil {
		t.Fatal(err)
	}
	svnWriteLink(t, filepath.Join(wc, "link"), "body.txt")
	nativeCommand(t, runner, wc, "svn", "add", "body.txt", "empty", "link")
	nativeCommand(t, runner, wc, "svn", "propset", "svn:special", "true", "link")
	nativeCommand(t, runner, wc, "svn", "propset", "svn:executable", "true", "body.txt")
	property := filepath.Join(root, "property")
	if err := os.WriteFile(property, []byte{' ', 0, 1, '\n'}, 0644); err != nil {
		t.Fatal(err)
	}
	nativeCommand(t, runner, wc, "svn", "propset", "custom:binary", "-F", property, ".")
	nativeCommand(t, runner, wc, "svn", "propset", "custom:directory", " directory \n", "empty")
	nativeCommand(t, runner, wc, "svn", "commit", "-m", "fixture values")
	nativeCommand(t, runner, wc, "svn", "update")
	return NewNative(wc, "svn", runner), runner
}
func TestSVNImmutableValuesWorkspacePromotionCleanup(t *testing.T) {
	t.Parallel()
	p, _ := svnFixture(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := p.TreeEntries(base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entries["."], "custom:binary") || !strings.Contains(entries["empty"], "custom:directory") || !strings.Contains(entries["body.txt"], "IGxlYWRpbmcKdHJhaWxpbmcKCg==") {
		t.Fatalf("native values omitted: %v", entries)
	}
	var body nativeEntry
	if err := json.Unmarshal([]byte(entries["body.txt"]), &body); err != nil || !bytes.Equal(body.Properties["svn:executable"], []byte("*")) {
		t.Fatalf("native executable property = %q, %v", body.Properties["svn:executable"], err)
	}
	var link nativeEntry
	if err := json.Unmarshal([]byte(entries["link"]), &link); err != nil || !bytes.Equal(link.Properties["svn:special"], []byte("*")) || string(link.Content) != "link body.txt" || entryMode(entries["link"]) != "120000" {
		t.Fatalf("native link material = %+v, %v", link, err)
	}
	workspace := filepath.Join(nativeFixtureDirectory(t), "candidate")
	handle := PlanWorkspace("svn", base, "owned", "candidate")
	if err = p.CreateWorkspace(workspace, base, "bound copy", handle); err != nil {
		t.Fatal(err)
	}
	candidate := p.At(workspace, handle)
	created, err := candidate.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if created == base {
		t.Fatal("URL copy must keep its actual native identity")
	}
	a, _ := p.TreeDigest(base)
	b, _ := candidate.TreeDigest(created)
	if a != b {
		t.Fatal("native copy changed complete values")
	}
	if err = candidate.IsAncestorOrEqual(base, created); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(workspace, "body.txt"), []byte(" changed \n\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(workspace, "binary"), []byte{0, 1, 2, 255}, 0644); err != nil {
		t.Fatal(err)
	}
	if err = candidate.Track([]string{"body.txt", "binary"}); err != nil {
		t.Fatal(err)
	}
	if err = candidate.Commit("bound candidate", "HEAD"); err != nil {
		t.Fatal(err)
	}
	identity, err := candidate.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err = candidate.VerifyReady(); err != nil {
		t.Fatal(err)
	}
	changes, err := p.Changes(base, identity)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, change := range changes {
		paths = append(paths, change.Path)
	}
	if err = p.ApplyArtifact(identity, paths); err != nil {
		t.Fatal(err)
	}
	pending, err := p.Pending(base, identity)
	if err != nil {
		t.Fatal(err)
	}
	if !pending.Equal {
		t.Fatal("promotion did not preserve native values")
	}
	if err = p.Commit("bound promotion", "HEAD"); err != nil {
		t.Fatal(err)
	}
	final, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	q, _ := p.TreeDigest(identity)
	f, _ := p.TreeDigest(final)
	if q != f {
		t.Fatal("candidate/final values differ")
	}
	if err = p.CleanupWorkspace(workspace, "bound cleanup", handle); err != nil {
		t.Fatal(err)
	}
	absent, err := p.WorkspaceAbsent(workspace, handle)
	if err != nil || !absent {
		t.Fatalf("native resources remain: %v", err)
	}
	again, err := p.TreeDigest(identity)
	if err != nil || again != q {
		t.Fatal("cleanup destroyed immutable evidence")
	}
}
func TestNativeRawRunnerPreservesBytesAndStdin(t *testing.T) {
	t.Parallel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input := []byte{' ', 'x', 0, 255, '\n', '\n'}
	body, err := (ExecRunner{}).RunRaw(nativeFixtureDirectory(t), executable, input, "-test.run=^TestNativeRawRunnerEcho$", "native-raw-echo")
	if err != nil || !bytes.Equal(body, input) {
		t.Fatalf("raw bytes changed: %q %v", body, err)
	}
}

func TestNativeRawRunnerEcho(t *testing.T) {
	if os.Args[len(os.Args)-1] != "native-raw-echo" {
		return
	}
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

const p4FixturePassword = "FixturePassword!123"

func privateP4Environment(root string) []string {
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(name), "P4") {
			env = append(env, entry)
		}
	}
	return append(env,
		"P4ENVIRO="+filepath.Join(root, "p4env"),
		"P4TICKETS="+filepath.Join(root, "p4tickets"),
		"P4TRUST="+filepath.Join(root, "p4trust"),
		"P4CONFIG=.fixture-p4-config",
		"P4PASSWD="+p4FixturePassword,
	)
}
func p4Fixture(t *testing.T) (*Provider, *nativeTestRunner) {
	t.Helper()
	return p4CharsetFixture(t, "")
}

// p4CharsetFixture serves a client of the given character set from a Unicode
// server, or without one from a server that leaves text as it is.
func p4CharsetFixture(t *testing.T, charset string) (*Provider, *nativeTestRunner) {
	t.Helper()
	for _, tool := range []string{"p4", "p4d"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	root := CanonicalPath(nativeFixtureDirectory(t))
	runner := &nativeTestRunner{user: "fixture", client: "main", log: nativeFixtureLog(t), p4env: privateP4Environment(root)}
	if charset != "" {
		runner.p4env = append(runner.p4env, "P4CHARSET="+charset)
	}
	// A parallel CI package can take the probed port between close and the
	// bind, and a loaded runner can outlast the readiness budget; each attempt
	// re-picks a port and gets its own fresh server root, so a lost bind leaves
	// nothing half-initialized for the next one.
	var server *exec.Cmd
	var owned *testservice.Service
	var err error
	var probeErr error
	for attempt := 1; attempt <= 5; attempt++ {
		listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatal(listenErr)
		}
		runner.port = listener.Addr().String()
		listener.Close()
		serverRoot := filepath.Join(root, fmt.Sprintf("server-%d", attempt))
		if err = os.MkdirAll(serverRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if charset != "" {
			nativeCommand(t, ExecRunner{}, root, "p4d", "-r", serverRoot, "-xi")
		}
		server = exec.Command("p4d", "-r", serverRoot, "-p", runner.port)
		server.Env = runner.p4env
		server.Stdout, server.Stderr = runner.log, runner.log
		if owned, err = testservice.Start(server); err != nil {
			probeErr = err
		} else {
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
				if _, probeErr = runner.Run(root, "p4", "info"); probeErr == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if probeErr == nil {
				break
			}
		}
		if owned != nil {
			_ = owned.Stop()
		}
		t.Logf("p4d attempt %d on %s failed: %v", attempt, runner.port, probeErr)
	}
	if probeErr != nil {
		body, readErr := os.ReadFile(runner.log.Name())
		t.Fatalf("private p4d did not start after 5 attempts: address=%s log=%q readError=%v probe=%v\n%s", runner.port, runner.log.Name(), readErr, probeErr, body)
	}
	runner.server = owned
	t.Cleanup(func() {
		_ = owned.Stop()
	})
	if _, err := runner.RunRaw(root, "p4", []byte(p4FixturePassword+"\n"+p4FixturePassword+"\n"), "passwd"); err != nil {
		t.Fatalf("set private p4 password: %v", err)
	}
	if _, err := runner.RunRaw(root, "p4", []byte(p4FixturePassword+"\n"), "login"); err != nil {
		t.Fatalf("log in to private p4 server: %v", err)
	}
	wc := filepath.Join(root, "main")
	if err = os.MkdirAll(wc, 0755); err != nil {
		t.Fatal(err)
	}
	spec := "Client: main\nOwner: fixture\nRoot: " + wc + "\nLineEnd: local\nView:\n\t//depot/main/... //main/...\n"
	if _, err = runner.RunRaw(wc, "p4", []byte(spec), "client", "-i"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(wc, "body.txt"), []byte(" leading\ntrailing\n\n"), 0755); err != nil {
		t.Fatal(err)
	}
	nativeCommand(t, runner, wc, "p4", "add", "-t", "text+x", "body.txt")
	nativeCommand(t, runner, wc, "p4", "submit", "-d", "fixture values")
	return NewNative(wc, "p4", runner).At(wc, WorkspaceHandle{Client: "main"}), runner
}

func TestP4ConnectionBindingSurvivesReopen(t *testing.T) {
	p, runner := p4Fixture(t)
	for _, entry := range runner.p4env {
		name, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(name), "P4") {
			t.Setenv(name, value)
		}
	}
	base := nativeIdentityAt(t, p)
	id, err := decodeNative(base)
	if err != nil || id.Address != runner.port {
		t.Fatalf("bound address differs from actual connection: %q %v", id.Address, err)
	}
	reopened := NewNative(p.Root(), "p4", nil).At(p.Root(), WorkspaceHandle{Client: id.Client, Source: base})
	if current, err := reopened.Resolve(); err != nil || current != base {
		t.Fatalf("reopened native binding differs: %q %v", current, err)
	}
	const create, cleanup = "create registered workspace", "release registered workspace"
	workspace := filepath.Join(t.TempDir(), "editing")
	handle := PlanWorkspace("p4", base, "bound", "editing")
	if err := p.CreateWorkspace(workspace, base, create, handle); err != nil {
		t.Fatal(err)
	}
	t.Setenv("P4PORT", "127.0.0.1:1")
	t.Setenv("P4USER", "unrelated-user")
	t.Setenv("P4CLIENT", "unrelated-client")
	parent := NewNative(p.Root(), "p4", nil)
	if exists, err := parent.WorkspaceExists(workspace, handle); err != nil || !exists {
		t.Fatal("registered workspace was not found from its handle", exists, err)
	}
	if absent, err := parent.WorkspaceAbsent(workspace, handle); err != nil || absent {
		t.Fatal("registered workspace was incorrectly absent", absent, err)
	}
	if _, err := parent.WorkspaceExists(filepath.Join(t.TempDir(), "other"), handle); err == nil || !strings.Contains(err.Error(), "registered client root differs") {
		t.Fatal("registered client root was not checked", err)
	}
	observed, found, err := parent.ObservedWorkspace(workspace, base, create, handle)
	if err != nil || !found {
		t.Fatal("registered workspace operation was not recovered", found, err)
	}
	if original, err := decodeNative(observed); err != nil || original.Address != runner.port || original.User != id.User || original.Client != handle.Client {
		t.Fatal("original workspace identity changed", original, err)
	}
	if err := parent.CleanupWorkspace(workspace, cleanup, handle); err != nil {
		t.Fatal(err)
	}
	if found, err := parent.ObservedWorkspaceCleanup(base, cleanup, handle); err != nil || !found {
		t.Fatal("original workspace deletion was not recovered", found, err)
	}
	if absent, err := parent.WorkspaceAbsent(workspace, handle); err != nil || !absent {
		t.Fatal("original registered workspace remained after cleanup", absent, err)
	}
}

func TestP4RunnerUsesDeclaredWorkingDirectory(t *testing.T) {
	p, runner := p4Fixture(t)
	unauthenticated := *runner
	unauthenticated.p4env = append(append([]string(nil), runner.p4env...),
		"P4TICKETS="+filepath.Join(t.TempDir(), "tickets"), "P4PASSWD=incorrect-password")
	if _, err := unauthenticated.Run(p.Root(), "p4", "client", "-o"); err == nil {
		t.Fatal("private server accepted unauthenticated client access")
	}
	for _, test := range []struct{ name, dir string }{{"absolute", p.Root()}, {"relative", "main"}, {"process", ""}} {
		t.Run(test.name, func(t *testing.T) {
			cwd := filepath.Dir(p.Root())
			if test.dir == "" {
				cwd = p.Root()
			}
			original, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(cwd); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chdir(original); err != nil {
					t.Errorf("restore test working directory: %v", err)
				}
			})
			t.Setenv("PWD", t.TempDir())
			path := "directory-" + test.name + ".txt"
			if err := os.WriteFile(filepath.Join(p.Root(), path), []byte("workspace content\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := runner.Run(test.dir, "p4", "add", path); err != nil {
				t.Fatal(err)
			}
			records, err := p.p4JSON("fstat", "//main/"+path)
			if err != nil || len(records) != 1 || records[0]["depotFile"] != "//depot/main/"+path || !SamePath(records[0]["clientFile"], filepath.Join(p.Root(), path)) {
				t.Fatalf("native file identity = %v, %v", records, err)
			}
		})
	}
}

func TestP4ImmutableFiletypeWorkspacePromotionCleanup(t *testing.T) {
	t.Parallel()
	p, runner := p4Fixture(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(nativeFixtureDirectory(t), "candidate")
	handle := PlanWorkspace("p4", base, "owned", "candidate")
	if err = p.CreateWorkspace(workspace, base, "bound populate", handle); err != nil {
		t.Fatal(err)
	}
	candidate := p.At(workspace, handle)
	created, err := candidate.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	a, _ := p.TreeDigest(base)
	b, _ := candidate.TreeDigest(created)
	if a != b {
		t.Fatalf("P4 copy values changed: %s %s", a, b)
	}
	if err = os.WriteFile(filepath.Join(workspace, "body.txt"), []byte{0, 1, 255, '\n'}, 0755); err != nil {
		t.Fatal(err)
	}
	if err = candidate.Track([]string{"body.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err = candidate.p4Raw(nil, "reopen", "-t", "binary+x", filepath.Join(workspace, "body.txt")); err != nil {
		t.Fatal(err)
	}
	if err = candidate.Commit("bound candidate", "HEAD"); err != nil {
		t.Fatal(err)
	}
	identity, err := candidate.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := candidate.TreeEntries(identity)
	if err != nil {
		t.Fatal(err)
	}
	var value nativeEntry
	if err := json.Unmarshal([]byte(entries["body.txt"]), &value); err != nil || value.Filetype != "binary+x" || !bytes.Equal(value.Content, []byte{0, 1, 255, '\n'}) {
		t.Fatalf("immutable binary bytes/filetype differ: %+v %v", value, err)
	}
	if err = p.ApplyArtifact(identity, []string{"body.txt"}); err != nil {
		t.Fatal(err)
	}
	pending, err := p.Pending(base, identity)
	if err != nil {
		t.Fatal(err)
	}
	if !pending.Equal {
		t.Fatalf("P4 pending values differ from candidate: %+v", pending)
	}
	if err = p.Commit("bound promotion", "HEAD"); err != nil {
		t.Fatal(err)
	}
	final, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	q, _ := p.TreeDigest(identity)
	f, _ := p.TreeDigest(final)
	if q != f {
		t.Fatal("P4 final values differ")
	}
	if err = p.CleanupWorkspace(workspace, "bound cleanup", handle); err != nil {
		t.Fatal(err)
	}
	absent, err := p.WorkspaceAbsent(workspace, handle)
	if err != nil || !absent {
		t.Fatalf("P4 resource remains %v", err)
	}
	after, err := p.TreeDigest(identity)
	if err != nil || after != q {
		t.Fatal("P4 cleanup destroyed candidate reproduction")
	}
	if runner.didLose {
		t.Fatal("unexpected response loss")
	}
}

// A successful root-property commit moves the root while untouched WC nodes
// retain their base revisions until the exact submitted operation is updated.
func TestSVNObservedCommitRequiresWorkingCopySynchronization(t *testing.T) {
	t.Parallel()
	p, runner := svnFixture(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	nativeCommand(t, runner, p.root, "svn", "propset", "custom:delivery", "changed", p.root)
	message := "bound interrupted delivery"
	runner.lost = "commit"
	if err := p.Commit(message, "HEAD"); err == nil || !runner.didLose {
		t.Fatal("actual SVN commit response-loss window not reached")
	}
	runner.lost = ""
	observed, found, err := p.ObservedCommit(base, message)
	if err != nil || !found {
		t.Fatalf("native operation absent: %s %t %v", observed, found, err)
	}
	head, err := p.Resolve()
	if err != nil || head != observed {
		t.Fatal("working-copy root did not move to the actual commit")
	}
	status, err := p.Status()
	if err != nil || status != "" {
		t.Fatalf("committed mixed revision was reported as a changed path: %s %v", status, err)
	}
	pending, err := p.Pending(base, observed)
	if err != nil || !pending.Clean || !pending.Equal {
		t.Fatalf("native operation has independent business changes: %+v %v", pending, err)
	}
	t.Logf("actual commit exists, root equals observed identity, business pending clean/equal, strict readiness rejects: %v", p.VerifyReady())
	// Another repository commit cannot move this continuation to HEAD.
	other := filepath.Join(nativeFixtureDirectory(t), "other")
	nativeCommand(t, runner, "", "svn", "checkout", mustNativeScope(t, observed), other)
	nativeCommand(t, runner, other, "svn", "propset", "custom:later", "unrelated", other)
	nativeCommand(t, runner, other, "svn", "commit", "-m", "unrelated later operation", other)
	if err := p.Synchronize(observed); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyReady(); err != nil {
		t.Fatal(err)
	}
	after, err := p.Resolve()
	if err != nil || after != observed {
		t.Fatal("continuation updated beyond its exact operation")
	}
	count, err := p.CommitCount(base, observed)
	if err != nil || count != 1 {
		t.Fatal("continuation submitted another operation")
	}
}

func mustNativeScope(t *testing.T, identity string) string {
	t.Helper()
	value, err := decodeNative(identity)
	if err != nil {
		t.Fatal(err)
	}
	return value.Scope
}

func TestGitCommitObservationLeavesHistoryRecoveryToIdentity(t *testing.T) {
	runner := &stubRunner{}
	p := New(t.TempDir(), runner)
	observed, found, err := p.ObservedCommit("base", "message")
	if err != nil || found || observed != "" || len(runner.commands) != 0 {
		t.Fatalf("git remote commit observation = %q %t %v; commands=%v", observed, found, err, runner.commands)
	}
}

func TestGitIntegrationObservationCarriesMergeHead(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "merge-head"), []byte(headIdentity+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &stubRunner{responses: map[string]string{"git rev-parse --git-path MERGE_HEAD": "merge-head", "git ls-files --stage -z": "100644 " + headIdentity + " 0\tapp.go\x00"}}
	p := New(root, runner)
	observation, err := p.ObserveIntegration("base", headIdentity)
	if err != nil || !observation.Started || observation.MergeHead != headIdentity || observation.Lineage != headIdentity || len(observation.Entries) != 1 {
		t.Fatalf("integration observation = %+v %v", observation, err)
	}
	if err := p.VerifyIntegrationPrefix(headIdentity, observation); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyIntegrationPrefix(strings.Repeat("a", 40), observation); err == nil {
		t.Fatal("foreign incoming identity accepted")
	}
}
