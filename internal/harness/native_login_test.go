package harness

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/host"
)

const loginTestAddress = "https://login.example.test/oauth?client_id=cli&redirect_uri=http%3A%2F%2F127.0.0.1%3A4000%2Fcallback&state=fixture&scope=plan"

// TestNativeLoginProgram is the official login program of the fixture platform:
// it prints its page's address in pieces, waits for the user and ends.
func TestNativeLoginProgram(t *testing.T) {
	directory := os.Getenv("NATIVE_LOGIN_PROGRAM")
	if directory == "" {
		t.Skip("runs only as the fixture platform's login program")
	}
	if os.Getenv("NATIVE_LOGIN_STEP") == "trial" {
		if err := os.WriteFile(filepath.Join(directory, "tried"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	fmt.Print("Open this URL to sign in:\n" + loginTestAddress[:40])
	time.Sleep(20 * time.Millisecond)
	fmt.Print(loginTestAddress[40:] + "\nHelp: https://help.example.test/\n")
	// Each login takes a decision of its own.
	for {
		if os.Remove(filepath.Join(directory, "authorized")) == nil {
			return
		}
		if os.Remove(filepath.Join(directory, "denied")) == nil {
			fmt.Println("Login failed for someone@example.test: access_denied")
			os.Exit(1)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// loginTestPlatform is a platform whose session needs a login.
type loginTestPlatform struct {
	directory string
	// page is held while the user has the opened page.
	page     sync.Mutex
	opened   chan string
	shortcut string
	// model is the one a request names.
	model    string
	silent   bool
	unusable bool
	empty    bool
	checks   atomic.Int32
	sessions atomic.Int32
}

// newLoginTestPlatform answers the opened page with the named user decision.
func newLoginTestPlatform(t *testing.T, decide func(*loginTestPlatform) error) *loginTestPlatform {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	p := &loginTestPlatform{directory: t.TempDir(), opened: make(chan string, 8), model: "account-model"}
	open := openNativeLoginPage
	t.Cleanup(func() {
		p.page.Lock()
		defer p.page.Unlock()
		openNativeLoginPage = open
	})
	openNativeLoginPage = func(address, shortcut string) error {
		p.page.Lock()
		defer p.page.Unlock()
		p.shortcut = shortcut
		p.opened <- address
		if err := os.WriteFile(shortcut, []byte(address), 0o600); err != nil {
			return err
		}
		return decide(p)
	}
	return p
}

func (p *loginTestPlatform) mark(name string) error {
	return os.WriteFile(filepath.Join(p.directory, name), nil, 0o600)
}

func authorizeLogin(p *loginTestPlatform) error { return p.mark("authorized") }

func (p *loginTestPlatform) run(t *testing.T, probe bool) error {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(step string) nativeLoginCommand {
		return nativeLoginCommand{argv: []string{executable, "-test.run=^TestNativeLoginProgram$"}, directory: p.directory, failure: step + " failed",
			environment: map[string]string{"NATIVE_LOGIN_PROGRAM": p.directory, "NATIVE_LOGIN_STEP": step}}
	}
	login := command("login")
	login.printsPage = true
	implementation := nativeImplementation{
		login: nativeLogin{
			signedIn: func(map[string]any, string) (bool, error) {
				p.checks.Add(1)
				return !p.unusable && nativeRegularFile(filepath.Join(p.directory, "tried")), nil
			},
			commands: func(map[string]any, string) ([]nativeLoginCommand, error) {
				return []nativeLoginCommand{login, command("trial")}, nil
			},
		},
		execute: func(any, string, bool, ExecutionServices) (map[string]any, error) {
			p.sessions.Add(1)
			if p.silent {
				select {}
			}
			if p.empty {
				return nil, &blockedError{message: "no models", cause: errNativeModelUnavailable}
			}
			return map[string]any{}, nil
		},
		observe: func(string, ExecutionServices) (map[string]any, error) { return map[string]any{}, nil },
	}
	_, err = executeNative(implementation, map[string]any{"provider": "zcode", "model": p.model}, t.TempDir(), probe, ExecutionServices{})
	return err
}

func TestNativeExecutionSignsInBeforeItsSession(t *testing.T) {
	for name, probe := range map[string]bool{"model query": true, "execution": false} {
		t.Run(name, func(t *testing.T) {
			platform := newLoginTestPlatform(t, authorizeLogin)
			if err := platform.run(t, probe); err != nil {
				t.Fatal(err)
			}
			if platform.sessions.Load() != 1 || len(platform.opened) != 1 {
				t.Fatalf("sessions = %d, opened pages = %d, want one each", platform.sessions.Load(), len(platform.opened))
			}
			if address := <-platform.opened; address != loginTestAddress {
				t.Fatalf("opened page = %q, want the whole address", address)
			}
			if _, err := os.Stat(platform.shortcut); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the finished login kept its page's shortcut: %v", err)
			}
			// A login that is there opens nothing.
			if err := platform.run(t, probe); err != nil || platform.sessions.Load() != 2 || len(platform.opened) != 0 {
				t.Fatalf("signed-in run = %v, opened pages = %d", err, len(platform.opened))
			}
			// An expired one is signed in again.
			if err := os.Remove(filepath.Join(platform.directory, "tried")); err != nil {
				t.Fatal(err)
			}
			if err := platform.run(t, probe); err != nil || platform.sessions.Load() != 3 || len(platform.opened) != 1 {
				t.Fatalf("run after expiry = %v, opened pages = %d", err, len(platform.opened))
			}
		})
	}
}

// runTogether starts tasks that all lack a login before the user decides.
func (p *loginTestPlatform) runTogether(t *testing.T) []error {
	t.Helper()
	failures := make([]error, 4)
	var running sync.WaitGroup
	for index := range failures {
		running.Add(1)
		go func() {
			defer running.Done()
			failures[index] = p.run(t, false)
		}()
	}
	running.Wait()
	return failures
}

// awaitTasks holds the user's decision until every task has found no login; the
// task that signs in has checked twice by then.
func awaitTasks(p *loginTestPlatform) {
	for p.checks.Load() < 5 {
		time.Sleep(time.Millisecond)
	}
}

func TestNativeTasksShareOneLogin(t *testing.T) {
	platform := newLoginTestPlatform(t, func(p *loginTestPlatform) error {
		awaitTasks(p)
		return p.mark("authorized")
	})
	if err := errors.Join(platform.runTogether(t)...); err != nil {
		t.Fatal(err)
	}
	if platform.sessions.Load() != 4 || len(platform.opened) != 1 {
		t.Fatalf("sessions = %d, opened pages = %d, want 4 and 1", platform.sessions.Load(), len(platform.opened))
	}
}

func TestNativeTasksShareAnAbandonedLogin(t *testing.T) {
	platform := newLoginTestPlatform(t, func(p *loginTestPlatform) error {
		awaitTasks(p)
		return p.mark("denied")
	})
	for _, err := range platform.runTogether(t) {
		if message := blockedText(t, err); message != "ZCode 没有登录：login failed" {
			t.Fatalf("abandoned login = %q", message)
		}
	}
	if platform.sessions.Load() != 0 || len(platform.opened) != 1 {
		t.Fatalf("sessions = %d, opened pages = %d, want 0 and 1", platform.sessions.Load(), len(platform.opened))
	}
	// A task dispatched afterwards asks the user again.
	if err := platform.run(t, false); err == nil || len(platform.opened) != 2 {
		t.Fatalf("later task = %v, opened pages = %d", err, len(platform.opened))
	}
}

func TestNativeTasksShareALoginThatGaveNoUsableAccount(t *testing.T) {
	platform := newLoginTestPlatform(t, func(p *loginTestPlatform) error {
		awaitTasks(p)
		return p.mark("authorized")
	})
	platform.unusable = true
	for _, err := range platform.runTogether(t) {
		if message := blockedText(t, err); !strings.Contains(message, "这个账号不能用于这次任务") {
			t.Fatalf("unusable account = %q", message)
		}
	}
	if platform.sessions.Load() != 0 || len(platform.opened) != 1 {
		t.Fatalf("sessions = %d, opened pages = %d, want 0 and 1", platform.sessions.Load(), len(platform.opened))
	}
}

func TestNativeRequestWithoutAModelUsesThePlatformsOtherModels(t *testing.T) {
	for name, probe := range map[string]bool{"model query": true, "execution": false} {
		t.Run(name, func(t *testing.T) {
			platform := newLoginTestPlatform(t, func(p *loginTestPlatform) error { return p.mark("denied") })
			platform.model = ""
			if err := platform.run(t, probe); err != nil || platform.sessions.Load() != 1 || len(platform.opened) != 1 {
				t.Fatalf("abandoned login hid the other models: %v, opened pages = %d", err, len(platform.opened))
			}
			platform.empty = true
			if message := blockedText(t, platform.run(t, probe)); message != "ZCode 没有登录：login failed" {
				t.Fatalf("platform without models = %q", message)
			}
		})
	}
}

func TestNativeLoginStopsWaitingForTheUser(t *testing.T) {
	limit := nativeLoginTimeout
	nativeLoginTimeout = 2 * time.Second
	defer func() { nativeLoginTimeout = limit }()
	platform := newLoginTestPlatform(t, func(*loginTestPlatform) error { return nil })
	if message := blockedText(t, platform.run(t, false)); !strings.Contains(message, "没有登录：没有在时限内完成登录") {
		t.Fatalf("unanswered login = %q", message)
	}
}

func TestNativeLoginReportsAMachineWithoutABrowser(t *testing.T) {
	platform := newLoginTestPlatform(t, func(*loginTestPlatform) error { return errors.New("no browser") })
	if message := blockedText(t, platform.run(t, false)); message != "ZCode 没有登录：这台机器打不开浏览器，请在能打开浏览器的环境里先登录" {
		t.Fatalf("failure = %q", message)
	}
}

func TestNativeModelQueryLimitLeavesOutTheLogin(t *testing.T) {
	limit := nativeProbeTimeout
	nativeProbeTimeout = 300 * time.Millisecond
	defer func() { nativeProbeTimeout = limit }()
	platform := newLoginTestPlatform(t, func(p *loginTestPlatform) error {
		time.Sleep(2 * nativeProbeTimeout)
		return p.mark("authorized")
	})
	if err := platform.run(t, true); err != nil {
		t.Fatalf("the login used up the query's limit: %v", err)
	}
	platform.silent = true
	if message := blockedText(t, platform.run(t, true)); message != "模型查询一直没有结果，请检查该平台的登录或运行环境后重试" {
		t.Fatalf("unanswered query = %q", message)
	}
}

// silentPlatformQuery is both ends of one model query: the job process, and the
// platform program it starts, which answers nothing and ignores its closed input.
func silentPlatformQuery(started string) int {
	if len(os.Args) == 4 && os.Args[1] == "harness" {
		nativeProbeTimeout = 3 * time.Second
		return RunNative(os.Args[3], os.Stderr, ExecutionServices{})
	}
	if err := os.WriteFile(started, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 1
	}
	time.Sleep(time.Hour)
	return 0
}

func TestNativeModelQueryLeavesNoSilentPlatformBehind(t *testing.T) {
	started := filepath.Join(t.TempDir(), "pid")
	t.Setenv("NATIVE_SILENT_PLATFORM", started)
	home, workspace := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := host.LookupAdapter(host.Codex)
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, err = adapter.(host.SelectionAdapter).SelectionOptionsContext(t.Context(), workspace, executable, workspace, map[string]string{"codexExecutable": executable, "codexHome": home}, "")
	if err == nil || !strings.Contains(err.Error(), "模型查询一直没有结果") {
		t.Fatalf("silent platform = %v", err)
	}
	if elapsed := time.Since(began); elapsed > 20*time.Second {
		t.Fatalf("the query returned after %s", elapsed)
	}
	pid, err := strconv.Atoi(string(readBytes(t, started)))
	if err != nil {
		t.Fatal(err)
	}
	assertPeerDead(t, pid)
}
