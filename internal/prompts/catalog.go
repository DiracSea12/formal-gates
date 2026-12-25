package prompts

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/settings"

	"gopkg.in/yaml.v3"
)

var IDPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

var RequiredActionIDs = []string{"development-plan", "development-worker", "gate", "merge-resolution", "product-review", "qa-design-blackbox", "qa-design-whitebox", "qa-execution-blackbox", "qa-execution-whitebox", "qa-review-blackbox", "qa-review-whitebox", "repair-verification", "repair-worker", "requirement-edit", "start-readiness", "validation-observation"}

type PromptDefinition struct {
	ID          string
	Content     string
	Description string
	Layer       string        `json:",omitempty"`
	Path        string        `json:",omitempty"`
	Layers      []string      `json:",omitempty"`
	Shared      []SharedBlock `json:",omitempty"`
}

type SharedBlock struct {
	Name    string
	Content string
}

const (
	PackageLayer = "package"
	UserLayer    = "user"
	ProjectLayer = "project"
)

type PromptCatalog struct {
	Base    string
	Gates   []PromptDefinition
	Actions []PromptDefinition
}

func LoadPromptCatalog(root string) (PromptCatalog, error) {
	var catalog PromptCatalog
	if err := catalog.LoadWorkerPrompts(root); err != nil {
		return PromptCatalog{}, err
	}
	gates, err := discoverGates(PackageLayer, filepath.Join(promptRoot(root), "gates"), nil)
	if err != nil {
		return PromptCatalog{}, err
	}
	catalog.Gates = gates
	return catalog, nil
}

func promptRoot(root string) string {
	if strings.TrimSpace(root) == "" {
		return "."
	}
	return root
}

// ReadReviewerContract loads the text shared by the package's reviewers.
func ReadReviewerContract(root string) (string, error) {
	base, err := readPromptFile(filepath.Join(promptRoot(root), "prompts", "reviewer-base.md"))
	if err != nil {
		return "", fmt.Errorf("reviewer base: %w", err)
	}
	return base, nil
}

// LoadWorkerPrompts loads the package's reviewer contract and action prompts.
func (catalog *PromptCatalog) LoadWorkerPrompts(root string) error {
	base, err := ReadReviewerContract(root)
	if err != nil {
		return err
	}
	promptDir := filepath.Join(promptRoot(root), "prompts")
	actions, err := discoverPromptDirectory(filepath.Join(promptDir, "actions"), nil)
	if err != nil {
		return fmt.Errorf("action prompts: %w", err)
	}
	if err := validatePromptIDs("actions", actions, RequiredActionIDs); err != nil {
		return fmt.Errorf("action prompts: %w", err)
	}
	if err := expandSharedBlocks(filepath.Join(promptDir, "shared"), actions); err != nil {
		return fmt.Errorf("action prompts: %w", err)
	}
	catalog.Base, catalog.Actions = base, actions
	return nil
}

// LoadGateCatalog resolves each gate from project, user, then installed package.
// observe receives each validated source's exact bytes during the same read.
func LoadGateCatalog(packageRoot, projectRoot, home string, observe func(string, string, []byte)) (PromptCatalog, error) {
	packageGates, err := filepath.Abs(filepath.Join(promptRoot(packageRoot), "gates"))
	if err != nil {
		return PromptCatalog{}, err
	}
	gates, err := discoverGates(PackageLayer, packageGates, observe)
	if err != nil {
		return PromptCatalog{}, err
	}
	catalog := PromptCatalog{Gates: gates}
	for index := range catalog.Gates {
		gate := &catalog.Gates[index]
		gate.Layer, gate.Layers = PackageLayer, []string{PackageLayer}
		gate.Path = filepath.Join(packageGates, gate.ID+".md")
	}
	user, project := settings.GateDirs(projectRoot, home)
	for _, layer := range []struct{ name, dir string }{{UserLayer, user}, {ProjectLayer, project}} {
		if _, err := os.Stat(layer.dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return PromptCatalog{}, err
		}
		dir, err := filepath.Abs(layer.dir)
		if err != nil {
			return PromptCatalog{}, err
		}
		gates, err := discoverGates(layer.name, dir, observe)
		if err != nil {
			return PromptCatalog{}, err
		}
		for _, gate := range gates {
			gate.Layer, gate.Path, gate.Layers = layer.name, filepath.Join(dir, gate.ID+".md"), []string{layer.name}
			index := -1
			for i := range catalog.Gates {
				if catalog.Gates[i].ID == gate.ID {
					index = i
					break
				}
			}
			if index < 0 {
				catalog.Gates = append(catalog.Gates, gate)
			} else {
				gate.Layers = slices.Concat(catalog.Gates[index].Layers, gate.Layers)
				catalog.Gates[index] = gate
			}
		}
	}
	sort.Slice(catalog.Gates, func(i, j int) bool { return catalog.Gates[i].ID < catalog.Gates[j].ID })
	return catalog, nil
}

func PackageRouteCandidates(root string) ([]string, error) {
	gates, err := discoverGates(PackageLayer, filepath.Join(promptRoot(root), "gates"), nil)
	if err != nil {
		return nil, err
	}
	return (PromptCatalog{Gates: gates}).RouteCandidates(), nil
}

func validatePromptIDs(kind string, definitions []PromptDefinition, expected []string) error {
	ids := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		ids = append(ids, definition.ID)
	}
	if len(ids) != len(expected) {
		return fmt.Errorf("expected %s %s; found %s", kind, strings.Join(expected, ", "), strings.Join(ids, ", "))
	}
	for index, id := range expected {
		if ids[index] != id {
			return fmt.Errorf("expected %s %s; found %s", kind, strings.Join(expected, ", "), strings.Join(ids, ", "))
		}
	}
	return nil
}

func (catalog PromptCatalog) Gate(id string) (PromptDefinition, bool) {
	for _, gate := range catalog.Gates {
		if gate.ID == id {
			return gate, true
		}
	}
	return PromptDefinition{}, false
}

// Action returns the expanded duty with development enabled and no pending calls.
func (catalog PromptCatalog) Action(id string) (PromptDefinition, bool) {
	action, ok := catalog.ActionSource(id)
	return action.expanded(), ok
}

// ActionSource retains the original blocks needed by a continuing worker.
func (catalog PromptCatalog) ActionSource(id string) (PromptDefinition, bool) {
	for _, action := range catalog.Actions {
		if action.ID == id {
			return action, true
		}
	}
	return PromptDefinition{}, false
}

func (action PromptDefinition) expanded() PromptDefinition {
	action.Content = action.Duty(false, false)
	action.Shared = nil
	return action
}

// Duty selects instructions from the original named blocks in declaration order.
func (action PromptDefinition) Duty(developmentDisabled, commandOnly bool) string {
	if len(action.Shared) == 0 {
		return action.Content
	}
	parts := []string{action.Content}
	var omit string
	switch {
	case action.ID == "start-readiness" && developmentDisabled:
		omit = "development-plan-contract"
	case strings.HasPrefix(action.ID, "qa-design-") && commandOnly:
		// The design body and its coverage rules do not apply to a failed invocation.
		parts = nil
		omit = "qa-design"
	case strings.HasPrefix(action.ID, "qa-execution-"):
		omit = "qa-commands"
		if commandOnly {
			omit = "qa-execution"
		}
	}
	for _, block := range action.Shared {
		if block.Name != omit {
			parts = append(parts, block.Content)
		}
	}
	return strings.Join(parts, "\n\n")
}

// RouteCandidates returns ordinary gates, excluding the automatic merge gate.
func (catalog PromptCatalog) RouteCandidates() []string {
	ids := []string{}
	for _, gate := range catalog.Gates {
		if gate.ID == settings.MergeGateID {
			continue
		}
		ids = append(ids, gate.ID)
	}
	return ids
}

func discoverPromptDirectory(dir string, observe func(string, []byte)) ([]PromptDefinition, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	definitions := make([]PromptDefinition, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			if strings.HasSuffix(name, ".md") {
				return nil, fmt.Errorf("%s is not a direct regular file", name)
			}
			continue
		}
		if filepath.Ext(name) != ".md" {
			continue
		}
		id := strings.TrimSuffix(name, ".md")
		if !IDPattern.MatchString(id) {
			return nil, fmt.Errorf("invalid prompt filename %q", name)
		}
		path := filepath.Join(dir, name)
		data, content, err := readPrompt(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		description, err := PromptDescription(content)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if observe != nil {
			observe(path, data)
		}
		definitions = append(definitions, PromptDefinition{ID: id, Content: content, Description: description})
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].ID < definitions[j].ID })
	return definitions, nil
}

// A single attempt can change duties. Retain each applicable role's source
// blocks so a continuation can use them without reading the package again.
func expandSharedBlocks(dir string, actions []PromptDefinition) error {
	for index, action := range actions {
		metadata, body, err := promptFrontmatter(action.Content)
		if err != nil {
			return fmt.Errorf("%s.md: %w", action.ID, err)
		}
		if metadata == nil {
			continue
		}
		action.Content = body
		if node, found := metadata["shared"]; found {
			var names []string
			if err := node.Decode(&names); err != nil {
				return fmt.Errorf("%s.md: frontmatter shared: %w", action.ID, err)
			}
			for _, name := range names {
				if !IDPattern.MatchString(name) {
					return fmt.Errorf("%s.md: invalid shared block name %q", action.ID, name)
				}
				path := filepath.Join(dir, name+".md")
				if info, err := os.Lstat(path); err != nil {
					return fmt.Errorf("%s.md: shared block %s: %w", action.ID, name, err)
				} else if !info.Mode().IsRegular() {
					return fmt.Errorf("%s.md: shared block %s is not a direct regular file", action.ID, name)
				}
				block, err := readPromptFile(path)
				if err != nil {
					return fmt.Errorf("%s.md: shared block %s: %w", action.ID, name, err)
				}
				action.Shared = append(action.Shared, SharedBlock{Name: name, Content: block})
			}
		}
		if action.ID != "start-readiness" && !strings.HasPrefix(action.ID, "qa-design-") && !strings.HasPrefix(action.ID, "qa-execution-") {
			action = action.expanded()
		}
		actions[index] = action
	}
	return nil
}

// PromptDescription validates and reads metadata from normalized prompt content.
func PromptDescription(content string) (string, error) {
	metadata, _, err := promptFrontmatter(strings.TrimSpace(content))
	if err != nil || metadata == nil {
		return "", err
	}
	node, found := metadata["简介"]
	if !found {
		node = metadata["description"]
	}
	var description string
	if err := node.Decode(&description); err != nil {
		return "", fmt.Errorf("frontmatter description: %w", err)
	}
	return strings.TrimSpace(description), nil
}

// promptFrontmatter returns nil metadata when the content has no closed YAML
// mapping frontmatter; the body is then the original content.
func promptFrontmatter(content string) (map[string]yaml.Node, string, error) {
	frontmatter, present := strings.CutPrefix(strings.ReplaceAll(content, "\r\n", "\n"), "---\n")
	if !present {
		return nil, content, nil
	}
	lines := strings.Split(frontmatter, "\n")
	for index, line := range lines {
		if line != "---" {
			continue
		}
		var document yaml.Node
		if err := yaml.Unmarshal([]byte(strings.Join(lines[:index], "\n")), &document); err != nil {
			return nil, "", fmt.Errorf("frontmatter: %w", err)
		}
		if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
			return nil, content, nil
		}
		var metadata map[string]yaml.Node
		if err := document.Decode(&metadata); err != nil {
			return nil, "", fmt.Errorf("frontmatter: %w", err)
		}
		return metadata, strings.TrimSpace(strings.Join(lines[index+1:], "\n")), nil
	}
	return nil, content, nil
}

func readPromptFile(path string) (string, error) {
	_, content, err := readPrompt(path)
	return content, err
}

// readPrompt reads a prompt file's exact bytes and its trimmed, non-empty
// UTF-8 content.
func readPrompt(path string) ([]byte, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	if !utf8.Valid(data) {
		return nil, "", fmt.Errorf("content is not valid UTF-8")
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return nil, "", fmt.Errorf("content is empty")
	}
	return data, content, nil
}

// discoverGates reads one gate layer; reserved IDs belong to built-in roles.
func discoverGates(layer, dir string, observe func(string, string, []byte)) ([]PromptDefinition, error) {
	gates, err := discoverPromptDirectory(dir, func(path string, data []byte) {
		if observe != nil {
			observe(layer, path, data)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("%s gates %s: %w", layer, dir, err)
	}
	for _, gate := range gates {
		if gate.ID != settings.MergeGateID && !settings.IsOrdinaryGateID(gate.ID) {
			return nil, fmt.Errorf("%s gates %s: gate id %q is reserved", layer, dir, gate.ID)
		}
	}
	return gates, nil
}
