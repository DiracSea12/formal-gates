package qa

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/definition"
)

// CaseScratch is the directory of a run that holds the private directories of
// its cases.
const CaseScratch = "qa-cases"

// CaseDirectory is where every operation of one approved case in one workspace
// finds the data of the case.
func CaseDirectory(run, workspaceID, caseID string) string {
	return filepath.Join(run, CaseScratch, definition.DirectoryName(workspaceID, caseID))
}

// NewTrialDirectory creates a directory of its own for one trial of a case.
func NewTrialDirectory(run string) (string, error) {
	scratch := filepath.Join(run, CaseScratch)
	if err := os.MkdirAll(scratch, 0700); err != nil {
		return "", err
	}
	return os.MkdirTemp(scratch, "")
}

// TrialOutput keeps both ends of a long output of a tried command; the
// directory of its run holds all of it.
func TrialOutput(output string) string {
	const end = 500
	omitted := len(output) - 2*end
	if omitted <= 0 {
		return output
	}
	return strings.ToValidUTF8(output[:end], "") + fmt.Sprintf("\n[省略 %d 字节]\n", omitted) + strings.ToValidUTF8(output[end+omitted:], "")
}

// CaseEnvironment gives one case its own directories under base.
func CaseEnvironment(workspace, base string) map[string]string {
	temp := filepath.Join(base, "temp")
	return map[string]string{
		"FORMAL_GATES_WORKSPACE":     workspace,
		"FORMAL_GATES_QA_INPUT_DIR":  filepath.Join(base, "input"),
		"FORMAL_GATES_QA_WORK_DIR":   filepath.Join(base, "work"),
		"FORMAL_GATES_QA_OUTPUT_DIR": filepath.Join(base, "output"),
		"TMPDIR":                     temp,
		"TMP":                        temp,
		"TEMP":                       temp,
	}
}

// CreateCaseDirectories creates the directories a case environment names.
func CreateCaseDirectories(environment map[string]string) error {
	for name, value := range environment {
		if strings.HasPrefix(name, "FORMAL_GATES_QA_") || name == "TMPDIR" {
			if err := os.MkdirAll(value, 0700); err != nil {
				return err
			}
		}
	}
	return nil
}
