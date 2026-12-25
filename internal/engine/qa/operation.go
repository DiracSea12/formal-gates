package qa

import (
	"fmt"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// OperationKind is the closed invocation domain shared by development and QA.
type OperationKind string

const (
	OperationArgv  OperationKind = "ARGV"
	OperationShell OperationKind = "SHELL"
)

func OperationKinds() []string {
	return []string{string(OperationArgv), string(OperationShell)}
}

// Operation preserves approved arguments or a quoted invocation and optional input.
// Its workspace is supplied by the registered work binding.
type Operation struct {
	Kind    OperationKind `json:"kind"`
	Argv    []string      `json:"argv,omitempty"`
	Command string        `json:"command,omitempty"`
	Stdin   string        `json:"stdin,omitempty"`
}

// CommandOperation reads quoted arguments without expanding shell expressions.
// Backslashes remain literal except when escaping a quote or unquoted whitespace.
// No shell runs the call, so an unquoted operator is refused.
func CommandOperation(command string) (Operation, error) {
	var argv []string
	var word strings.Builder
	var quote rune
	started := false
	runes := []rune(command)
	flush := func() {
		if started {
			argv = append(argv, word.String())
			word.Reset()
			started = false
		}
	}
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if ch == '\\' && quote != '\'' && i+1 < len(runes) {
			next := runes[i+1]
			if next == '"' || quote == 0 && (next == '\'' || unicode.IsSpace(next)) {
				word.WriteRune(next)
				started = true
				i++
				continue
			}
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				word.WriteRune(ch)
			}
			continue
		}
		switch {
		case ch == '\'' || ch == '"':
			quote, started = ch, true
		case unicode.IsSpace(ch):
			flush()
		case strings.ContainsRune(";|&<>", ch):
			return Operation{}, shellOperatorError(runes[i:])
		default:
			word.WriteRune(ch)
			started = true
		}
	}
	if quote != 0 {
		return Operation{}, fmt.Errorf("verification call has an unclosed %c quote", quote)
	}
	flush()
	operation := Operation{Kind: OperationArgv, Argv: argv}
	_, err := operation.Invocation()
	return operation, err
}

func shellOperatorError(rest []rune) error {
	operator := string(rest[0])
	if len(rest) > 1 && rest[0] == rest[1] {
		operator += operator
	}
	return fmt.Errorf("verification call starts its program without a shell, so the unquoted %q would become an ordinary argument; write each command as its own check or operation, name the shell as in sh -c '...' or pwsh -NoProfile -Command '...', or quote the text if the program needs it literally", operator)
}

// CommandInvocation returns directly executable arguments from an authored call.
func CommandInvocation(command string) ([]string, error) {
	operation, err := CommandOperation(command)
	return operation.Argv, err
}

// Invocation uses the same execution model for development and QA checks.
func (operation Operation) Invocation() ([]string, error) {
	switch operation.Kind {
	case OperationArgv:
		if len(operation.Argv) > 0 && strings.TrimSpace(operation.Argv[0]) != "" && operation.Command == "" {
			return slices.Clone(operation.Argv), nil
		}
	case OperationShell:
		if strings.TrimSpace(operation.Command) != "" && len(operation.Argv) == 0 {
			return CommandInvocation(operation.Command)
		}
	}
	return nil, fmt.Errorf("operation requires exactly ARGV with a nonempty executable or SHELL with a nonempty command")
}

// CheckExecutables checks each program in the same order as its operations.
func CheckExecutables(operations []Operation, check func(string) error) error {
	for _, operation := range operations {
		argv, err := operation.Invocation()
		if err != nil {
			return err
		}
		if err := check(argv[0]); err != nil {
			return err
		}
	}
	return nil
}

func validateOperations(operations []Operation, path string) error {
	for i, operation := range operations {
		if _, err := operation.Invocation(); err != nil {
			return invalid(CodeInvalidCaseBinding, fmt.Sprintf("%s[%d]", path, i), err.Error())
		}
	}
	return nil
}

func validateCaseOperations(qaCase AcceptanceCase, path string) error {
	if err := validateOperations(qaCase.Operations, path+".operations"); err != nil {
		return err
	}
	if isGoTestRef(qaCase.TestRef) && len(qaCase.Operations) != 0 {
		return invalid(CodeInvalidCaseBinding, path+".operations", "Go test references derive their operation and cannot also declare operations")
	}
	return nil
}

func isGoTestRef(ref string) bool {
	file, _, found := strings.Cut(ref, "::")
	return found && strings.HasSuffix(file, "_test.go")
}

func validateTestFiles(files []string, path string) error {
	seen := map[string]bool{}
	for _, file := range files {
		if file == "." || !filepath.IsLocal(filepath.FromSlash(file)) || file != filepath.ToSlash(filepath.Clean(filepath.FromSlash(file))) || seen[file] {
			return invalid(CodeInvalidCaseBinding, path, "test files require unique repository-relative file paths")
		}
		seen[file] = true
	}
	return nil
}

// TestFiles projects only files associated with cases or their referenced
// shared steps; a delivery path declaration does not establish this relation.
func (manifest AcceptanceManifest) TestFiles() []string {
	files := map[string]struct{}{}
	for _, c := range manifest.Cases {
		for _, file := range c.Files {
			files[file] = struct{}{}
		}
		for step := range manifest.stepsForCase(c) {
			for _, file := range step.Files {
				files[file] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(files))
}

func (m AcceptanceManifest) stepsForCase(c AcceptanceCase) iter.Seq[SharedStep] {
	return func(yield func(SharedStep) bool) {
		for _, step := range m.SharedSteps {
			if slices.Contains(c.SharedSteps, step.ID) && !yield(step) {
				return
			}
		}
	}
}
