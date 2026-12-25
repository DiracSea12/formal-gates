package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/requirement"
)

// RepairSource selects an original numbered finding, including its instances.
// Entry zero selects the complete source document, for referenced requirements.
type RepairSource struct {
	Path  string `json:"path"`
	Entry int    `json:"entry"`
}

var repairEntry = regexp.MustCompile(`^(?:#{1,6} )?([0-9]+)[.、] `)

func repairSourceContent(data []byte, entry int) ([]byte, error) {
	if entry == 0 {
		return data, nil
	}
	if entry < 0 {
		return nil, fmt.Errorf("repair source entry must be nonnegative")
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	start := -1
	fence := ""
	for i, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[0]
			length := 0
			for length < len(trimmed) && trimmed[length] == marker {
				length++
			}
			fence = trimmed[:length]
			continue
		}
		match := repairEntry.FindSubmatch(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r")))
		if match == nil {
			continue
		}
		number, _ := strconv.Atoi(string(match[1]))
		if start >= 0 {
			return bytes.Join(lines[start:i], nil), nil
		}
		if number == entry {
			start = i
		}
	}
	if start < 0 {
		return nil, fmt.Errorf("original repair entry %d does not exist", entry)
	}
	return bytes.Join(lines[start:], nil), nil
}

// PrepareRepairRequirement archives original text before publishing any worker
// input. Content-addressed documents retain every scope revision; ordinary
// intake, worker rendering and review binding consume the same document.
func PrepareRepairRequirement(root, originalRun string, sources []RepairSource, previous string) (IntakePreview, error) {
	if !validRunID(originalRun) || len(sources) == 0 {
		return IntakePreview{}, fmt.Errorf("repair requires an original run and original source documents")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return IntakePreview{}, err
	}
	binding, err := OriginalRepairBinding(root, originalRun)
	if err != nil {
		return IntakePreview{}, err
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return IntakePreview{}, err
	}
	var document []byte
	context := "程序修复；恢复原运行：" + originalRun + "\n\n<!-- formal-gates-repair " + string(encoded) + " -->"
	if previous != "" {
		if !filepath.IsLocal(previous) || !strings.HasPrefix(filepath.ToSlash(previous), ".gates/tmp/repair-requirements/") {
			return IntakePreview{}, fmt.Errorf("previous repair requirement must be an archived repair document")
		}
		data, err := os.ReadFile(filepath.Join(root, previous))
		if err != nil {
			return IntakePreview{}, err
		}
		if _, err := requirement.ParseRequirementProjection(previous, data); err != nil {
			return IntakePreview{}, err
		}
		prior, err := RepairRequirementBinding(string(data))
		if err != nil || prior == nil || *prior != binding {
			return IntakePreview{}, fmt.Errorf("previous repair requirement belongs to a different original run or installation")
		}
		context += "\n修订前原需求：[原文](" + filepath.ToSlash(previous) + ")"
	}
	solution := "开发与各门审查均以本文件中留档的完整原文为范围。由既有工作流派发、接纳与返修；复杂度门和实现质量门分别执行。流程外结果不冒充原 run 的正式验收。"
	for index, source := range sources {
		sourcePath := source.Path
		if !filepath.IsAbs(sourcePath) {
			sourcePath = filepath.Join(root, sourcePath)
		}
		data, err := os.ReadFile(sourcePath)
		if err != nil {
			return IntakePreview{}, err
		}
		selected, err := repairSourceContent(data, source.Entry)
		if err != nil {
			return IntakePreview{}, fmt.Errorf("%s: %w", source.Path, err)
		}
		if len(bytes.TrimSpace(selected)) == 0 {
			return IntakePreview{}, fmt.Errorf("repair source is empty: %s", source.Path)
		}
		digest := sha256.Sum256(data)
		origin := fmt.Sprintf("%s；原条目 %d；原文件 sha256:%x", filepath.ToSlash(source.Path), source.Entry, digest)
		// A fence longer than every source fence preserves Markdown verbatim.
		fence := "````"
		for bytes.Contains(selected, []byte(fence)) {
			fence += "`"
		}
		body := "完整实现以下留档原文要求（包括实例和机主意见）：\n\n" + fence + "text\n" + string(selected) + "\n" + fence
		title := fmt.Sprintf("原文修复要求 %d", index+1)
		acceptance := "完整满足本条留档原文中的要求和实例；开发与独立门审查引用相同需求版本，失败不得通过收窄范围替换。"
		document, err = requirement.RenderSemanticChange("repair.md", document, requirement.SemanticChange{Title: &title, Requirement: &body, Source: &origin, Acceptance: &acceptance, Context: &context, Solution: &solution})
		if err != nil {
			return IntakePreview{}, err
		}
	}
	digest := sha256.Sum256(document)
	relative := filepath.ToSlash(filepath.Join(".gates", "tmp", "repair-requirements", originalRun, hex.EncodeToString(digest[:])+".md"))
	path := filepath.Join(root, filepath.FromSlash(relative))
	unlock, err := coordination.AcquirePathWaiting(filepath.Join(filepath.Dir(path), "archive.lock"), "repair requirement archive")
	if err != nil {
		return IntakePreview{}, err
	}
	defer unlock()
	if existing, err := os.ReadFile(path); err == nil {
		if !bytes.Equal(existing, document) {
			return IntakePreview{}, fmt.Errorf("repair requirement archive differs from its content identity: %s", relative)
		}
	} else if !os.IsNotExist(err) {
		return IntakePreview{}, err
	} else {
		if previous == "" {
			prior, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.md"))
			if err != nil {
				return IntakePreview{}, err
			}
			if len(prior) > 0 {
				return IntakePreview{}, fmt.Errorf("repair scope changed; supply --previous with the archived requirement being revised; prior conclusions remain bound to that version")
			}
		}
		if err := atomicfile.Publish(path, document, 0600, true); err != nil {
			return IntakePreview{}, err
		}
	}
	preview, err := PrepareIntake(root, relative, "", nil, true)
	if err == nil {
		err = CompleteIntakeClarification(&preview.IntakeCandidate)
	}
	return preview, err
}
