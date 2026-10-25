package prompts

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/lifecycle"

	"gopkg.in/yaml.v3"
)

var IDPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

var RequiredActionIDs = []string{"development-plan", "development-worker", "gate", "merge-resolution", "product-review", "qa-design-blackbox", "qa-design-whitebox", "qa-execution-blackbox", "qa-execution-whitebox", "qa-review-blackbox", "qa-review-whitebox", "repair-verification", "repair-worker", "start-readiness", "validation-observation"}

// 内置 QA 模式与合并验证的保留 ID。它们不是门文件，而是 CLI 识别的内置条目：
// blackbox（黑盒，真实 QA：在 QA 隔离工作区按当前需求设计、快照后对主工作区已构建
// 产品实际使用验证）与 whitebox（白盒，开发后读实现设计的结构测试）是正常路线的可选
// QA 模式；merge-qa 与 merge-gate 是分片 >= 2 的保留总任务实例自动附加的合并后验证，
// 不进入正常路线选择列表。
const (
	BlackboxQAID = "blackbox"
	WhiteboxQAID = "whitebox"
	MergeQAID    = "merge-qa"
	MergeGateID  = "merge-gate"
)

type PromptDefinition struct {
	ID          string
	Content     string
	Description string
}

type PromptCatalog struct {
	Base    string
	Gates   []PromptDefinition
	Actions []PromptDefinition
}

func LoadPromptCatalog(root string) (PromptCatalog, error) {
	root = lifecycle.CleanRoot(root)
	base, err := readPromptFile(filepath.Join(root, "prompts", "reviewer-base.md"))
	if err != nil {
		return PromptCatalog{}, fmt.Errorf("reviewer base: %w", err)
	}
	gates, err := discoverPromptDirectory(filepath.Join(root, "gates"))
	if err != nil {
		return PromptCatalog{}, fmt.Errorf("gate catalog: %w", err)
	}
	for _, gate := range gates {
		if gate.ID == "qa" || gate.ID == BlackboxQAID || gate.ID == WhiteboxQAID || gate.ID == MergeQAID {
			return PromptCatalog{}, fmt.Errorf("gate catalog: gate id %q is reserved for built-in QA", gate.ID)
		}
	}
	actions, err := discoverPromptDirectory(filepath.Join(root, "prompts", "actions"))
	if err != nil {
		return PromptCatalog{}, fmt.Errorf("action prompts: %w", err)
	}
	if err := validatePromptIDs("actions", actions, RequiredActionIDs); err != nil {
		return PromptCatalog{}, fmt.Errorf("action prompts: %w", err)
	}
	if err := expandSharedBlocks(filepath.Join(root, "prompts", "shared"), actions); err != nil {
		return PromptCatalog{}, fmt.Errorf("action prompts: %w", err)
	}

	return PromptCatalog{
		Base:    base,
		Gates:   gates,
		Actions: actions,
	}, nil
}

func PackageRouteCandidates(root string) ([]string, error) {
	catalog, err := LoadPromptCatalog(root)
	if err != nil {
		return nil, err
	}
	return catalog.RouteCandidates(), nil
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

func (catalog PromptCatalog) Action(id string) (PromptDefinition, bool) {
	for _, action := range catalog.Actions {
		if action.ID == id {
			return action, true
		}
	}
	return PromptDefinition{}, false
}

// RouteCandidates 返回正常路线的候选项：黑盒 QA、白盒 QA 与除合并门外的全部已
// 发现门。合并门是条件自动门，只在分片 >= 2 的保留总任务实例中自动附加，不进入
// 正常选择列表；合并 QA 同理。
func (catalog PromptCatalog) RouteCandidates() []string {
	ids := []string{BlackboxQAID, WhiteboxQAID}
	for _, gate := range catalog.Gates {
		if gate.ID == MergeGateID {
			continue
		}
		ids = append(ids, gate.ID)
	}
	return ids
}

func discoverPromptDirectory(dir string) ([]PromptDefinition, error) {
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
		content, err := readPromptFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		description, err := promptDescription(content)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		definitions = append(definitions, PromptDefinition{ID: id, Content: content, Description: description})
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].ID < definitions[j].ID })
	return definitions, nil
}

// Each worker receives only its own action prompt, so rules shared by several
// roles live once under prompts/shared and are named in the action's
// frontmatter `shared` list. They are appended in list order at load time, and
// the issued material freezes the expanded text like any other prompt content.
func expandSharedBlocks(dir string, actions []PromptDefinition) error {
	for index, action := range actions {
		metadata, body, err := promptFrontmatter(action.Content)
		if err != nil {
			return fmt.Errorf("%s.md: %w", action.ID, err)
		}
		if metadata == nil {
			continue
		}
		blocks := []string{body}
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
				blocks = append(blocks, block)
			}
		}
		actions[index].Content = strings.Join(blocks, "\n\n")
	}
	return nil
}

func promptDescription(content string) (string, error) {
	metadata, _, err := promptFrontmatter(content)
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
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("content is not valid UTF-8")
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return "", fmt.Errorf("content is empty")
	}
	return content, nil
}
