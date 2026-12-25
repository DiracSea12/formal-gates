package worker

import (
	"fmt"
	"strings"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

// Location selects published source evidence; it never carries a physical path.
type Location struct {
	Read            int `json:"read,omitempty"`
	Listing         int `json:"listing,omitempty"`
	Entry           int `json:"entry,omitempty"`
	Line            int `json:"line,omitempty"`
	RequirementLine int `json:"requirementLine,omitempty"`
}

// LocationFact is carried from the original verified read or listing evidence.
type LocationFact struct {
	Kind    string   `json:"kind"`
	Paths   []string `json:"paths,omitempty"`
	Content []byte   `json:"content,omitempty"`
}

// ResultSource carries the native verifier's answer and source-bound facts.
type ResultSource struct {
	Answer        []byte
	Digest        string
	Identity      string
	SourceResult  string
	TurnID        string
	LocationFacts []LocationFact
	Continuation  func() (workflow.NativeHandle, error)
}

// LocationPaths resolves the selections submitted in the named field.
func LocationPaths(field string, locations []Location, facts []LocationFact, document requirement.FrozenRequirementProjection) ([]string, error) {
	paths := []string{}
	for index, location := range locations {
		path, err := locationPath(location, facts, document)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", entryPath(field, index, 0), err)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func locationPath(location Location, facts []LocationFact, document requirement.FrozenRequirementProjection) (string, error) {
	if location.RequirementLine != 0 {
		if location != (Location{RequirementLine: location.RequirementLine}) || document.Path == "" {
			return "", fmt.Errorf("requirementLine 只能单独填写")
		}
		_, sourceLines, err := workflow.RequirementBusinessProjection(document.Content)
		if err != nil {
			return "", err
		}
		line, err := selectEntry(location.RequirementLine, sourceLines)
		if err != nil {
			return "", fmt.Errorf("requirementLine %w", err)
		}
		return fmt.Sprintf("%s:%d", document.Path, line), nil
	}
	number, kind := location.Read, "read"
	if number == 0 {
		number, kind = location.Listing, "listing"
	} else if location.Listing != 0 || location.Entry != 0 {
		return "", fmt.Errorf("read 和 listing 只能选一种")
	}
	if number < 1 || number > len(facts) || facts[number-1].Kind != kind {
		return "", fmt.Errorf("%s %d 不是本次读取或列表得到的编号", kind, number)
	}
	fact, entry := facts[number-1], location.Entry
	if kind == "read" {
		entry = 1
	}
	path, err := selectEntry(entry, fact.Paths)
	if err != nil || kind == "listing" || location.Line == 0 {
		return path, err
	}
	lines := strings.Split(strings.TrimSuffix(string(fact.Content), "\n"), "\n")
	if len(fact.Content) == 0 {
		lines = nil
	}
	if _, err := selectEntry(location.Line, lines); err != nil {
		return "", fmt.Errorf("line %w", err)
	}
	return fmt.Sprintf("%s:%d", path, location.Line), nil
}
