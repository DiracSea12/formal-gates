package testservice

import (
	"fmt"
	"strings"
)

// AuthenticatePerforceUser creates the fixture user of a private server and
// signs it in. A server that requires passwords refuses the user form and
// creates the user with its first password instead.
func AuthenticatePerforceUser(run func(input []byte, args ...string) ([]byte, error), user, password string) error {
	spec := fmt.Sprintf("User: %s\nEmail: %s@localhost\nFullName: %s\n", user, user, user)
	if _, err := run([]byte(spec), "user", "-i"); err != nil && !strings.Contains(err.Error(), "Password must be set") {
		return fmt.Errorf("create private p4 user: %w", err)
	}
	if _, err := run([]byte(password+"\n"+password+"\n"), "passwd"); err != nil {
		return fmt.Errorf("set private p4 password: %w", err)
	}
	if _, err := run([]byte(password+"\n"), "login"); err != nil {
		return fmt.Errorf("log in to private p4 server: %w", err)
	}
	return nil
}
