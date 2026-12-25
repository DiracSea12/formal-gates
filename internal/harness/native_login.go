package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/host"
	"formal-gates/internal/processowner"
	"formal-gates/internal/settings"
)

// nativeLogin is what a platform declares about its own login. A platform
// without a declaration never signs in.
type nativeLogin struct {
	// signedIn reports whether the request can use a login that is there now.
	signedIn func(request map[string]any, directory string) (bool, error)
	// commands are the official commands that sign in, in their order.
	commands func(request map[string]any, directory string) ([]nativeLoginCommand, error)
}

type nativeLoginCommand struct {
	argv        []string
	directory   string
	environment map[string]string
	// printsPage marks a command that prints its login page's address and
	// leaves opening it to the caller.
	printsPage bool
	// failure tells the user what it means when this command fails.
	failure string
}

// nativeLoginTimeout bounds one login, from its page to its last command.
var nativeLoginTimeout = 5 * time.Minute

// nativeLoginDirectory is one platform's login directory inside the program's
// own user directory.
func nativeLoginDirectory(provider string) (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(filepath.Dir(settings.UserPath(home)), "login", provider), err
}

// ensure signs the user in once when the request has no usable login. One login
// runs per platform on this machine, and requests that wait for it share its
// outcome.
func (l nativeLogin) ensure(request map[string]any, directory string) error {
	if l.signedIn == nil {
		return nil
	}
	needed := time.Now()
	if ok, err := l.signedIn(request, directory); ok || err != nil {
		return err
	}
	provider := nativeSelectionString(request["provider"])
	platform, err := host.Lookup(provider)
	if err != nil {
		return err
	}
	// Starting the host again cannot help, so this is no host failure.
	signedOut := func(reason string) error {
		return &blockedError{message: platform.ManifestName + " 没有登录：" + reason}
	}
	place, err := nativeLoginDirectory(platform.ID)
	if err != nil {
		return err
	}
	release, err := coordination.AcquirePathWaiting(filepath.Join(place, "login.lock"), platform.ManifestName+" login")
	if err != nil {
		return err
	}
	defer release()
	if ok, err := l.signedIn(request, directory); ok || err != nil {
		return err
	}
	outcome := filepath.Join(place, "failure.json")
	if reason := nativeLoginFailureSince(outcome, needed); reason != "" {
		return signedOut(reason)
	}
	commands, err := l.commands(request, directory)
	if err != nil {
		return signedOut(err.Error())
	}
	failure := runNativeLogin(commands, place)
	if failure == nil {
		if ok, err := l.signedIn(request, directory); ok || err != nil {
			return err
		}
		failure = errors.New("登录已经完成，但这个账号不能用于这次任务，请确认账号和套餐")
	}
	if err := writeAtomicJSON(outcome, nativeLoginFailure{Ended: time.Now(), Reason: failure.Error()}); err != nil {
		return err
	}
	return signedOut(failure.Error())
}

// nativeLoginFailure is a login that left the user without a usable account.
type nativeLoginFailure struct {
	Ended  time.Time `json:"ended"`
	Reason string    `json:"reason"`
}

// nativeLoginFailureSince is why the latest login failed if that was after since.
func nativeLoginFailureSince(path string, since time.Time) string {
	var failure nativeLoginFailure
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &failure) != nil || !failure.Ended.After(since) {
		return ""
	}
	return failure.Reason
}

func runNativeLogin(commands []nativeLoginCommand, place string) error {
	shortcut := filepath.Join(place, "login.url")
	defer os.Remove(shortcut)
	ctx, cancel := context.WithTimeout(context.Background(), nativeLoginTimeout)
	defer cancel()
	for _, command := range commands {
		if err := command.run(ctx, shortcut); err != nil {
			return err
		}
	}
	return nil
}

// run runs one official command to its end. Its output can carry account
// details, so none of it is reported.
func (c nativeLoginCommand) run(ctx context.Context, shortcut string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.Command(c.argv[0], c.argv[1:]...)
	cmd.Dir, cmd.Env = c.directory, nativeChildEnvironment(c.environment)
	// A program the command leaves behind must not hold its output open. The
	// command itself succeeded when only that program is waited for.
	cmd.WaitDelay = 5 * time.Second
	if c.printsPage {
		page := &nativeLoginPage{show: func(address string) {
			if openNativeLoginPage(address, shortcut) != nil {
				cancel(errors.New("这台机器打不开浏览器，请在能打开浏览器的环境里先登录"))
			}
		}}
		cmd.Stdout, cmd.Stderr = page, page
	}
	settle, err := startNativeChild(cmd)
	if err != nil {
		return err
	}
	if settle != nil {
		defer func() { _ = settle() }()
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			return errors.New(c.failure)
		}
		return nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-exited
		if ctx.Err() == context.DeadlineExceeded {
			return errors.New("没有在时限内完成登录")
		}
		return context.Cause(ctx)
	}
}

var nativeLoginAddress = regexp.MustCompile(`https?://\S+`)

// nativeLoginPage shows the first address in a login command's output.
type nativeLoginPage struct {
	output []byte
	show   func(address string)
}

func (p *nativeLoginPage) Write(body []byte) (int, error) {
	if p.show == nil {
		return len(body), nil
	}
	p.output = append(p.output, body...)
	// Only a finished line holds the whole address.
	finished := p.output[:bytes.LastIndexByte(p.output, '\n')+1]
	if address := nativeLoginAddress.Find(finished); address != nil {
		go p.show(string(address))
		p.show = nil
	}
	return len(body), nil
}

// openNativeLoginPage shows an address in the user's default browser, which has
// to outlive the task that asked for the login.
var openNativeLoginPage = func(address, shortcut string) error {
	switch runtime.GOOS {
	case "windows":
		// The shell starts what explorer opens outside this task's job. Explorer
		// takes an address with "&" only from a shortcut file, and exits with 1
		// even when it opened it.
		if err := os.WriteFile(shortcut, []byte("[InternetShortcut]\r\nURL="+address+"\r\n"), 0o600); err != nil {
			return err
		}
		err := exec.Command("explorer.exe", shortcut).Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil
		}
		return err
	case "darwin":
		return exec.Command("open", address).Run()
	default:
		cmd := exec.Command("xdg-open", address)
		cmd.SysProcAttr = processowner.Attributes()
		return cmd.Run()
	}
}
