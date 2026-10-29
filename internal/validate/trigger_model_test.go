//go:build qastructure

package validate

// Trigger contracts have one source in SKILL.md; installation retains its bytes
// and publishes that source's managed host rule.
import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func readWorktreeFile(t *testing.T, relative string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repoRootValidateTest(t), filepath.FromSlash(relative)))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
func assertHasText(t *testing.T, text, want string) {
	t.Helper()
	if !strings.Contains(strings.Join(strings.Fields(text), ""), strings.Join(strings.Fields(want), "")) {
		t.Fatalf("required policy %q is absent", want)
	}
}
func skillDescription(t *testing.T, text string) string {
	t.Helper()
	frontmatter, body, ok := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---\n")
	if !strings.HasPrefix(text, "---\n") || !ok || body == "" {
		t.Fatal("skill frontmatter is incomplete")
	}
	for _, line := range strings.Split(frontmatter, "\n") {
		if strings.HasPrefix(line, "description:") {
			return line
		}
	}
	t.Fatal("skill description is absent")
	return ""
}

func TestSkillDescriptionDeclaresTriggerModel(t *testing.T) {
	description := skillDescription(t, readWorktreeFile(t, "SKILL.md"))
	for _, rule := range []string{"用户明确要求走正式流程时才进入完整受理流程", "默认提醒一次", "若需走 formal-gates 流程，可直接提出", "大/复杂需求在需求与方案确认、准备开做时再额外强调一次", "执行行为由保存配置的启用节点决定"} {
		assertHasText(t, description, rule)
	}
}
func TestSkillIntakeBodyDeclaresDefaultRemindOnce(t *testing.T) {
	skill := readWorktreeFile(t, "SKILL.md")
	for _, rule := range []string{"默认提醒一次", "检测到复杂需求，建议走 formal-gates 流程", "非修改性的提问、解释、诊断和 review 不触发正式流程", "主代理不得自行触发", "先读取上下文、仓库和既有决定", "只询问影响范围、公开行为、验收或主要架构的实质缺口", "完整明确的需求不反复提问，但须明确说明无待澄清问题", "workflow start --precheck --clarification-complete", "标记当前完整材料的澄清完成并读取结构投影，完整原材料与精确 revision 由程序留档供查阅，对话只说明当前实际问题和具体方案", "不粘贴全文、哈希、JSON 审查流水或累计用户评论", "REQ/AC 结构须在启动确认前通过校验", "用户在对话明确回复", "模型据此调用 confirm_start 或既有 workflow start", "程序不扫描聊天或鉴别回复来源", "不再请求启动弹窗"} {
		assertHasText(t, skill, rule)
	}
}
func TestSkillIntakeExplainsOrderedSteps(t *testing.T) {
	skill := readWorktreeFile(t, "SKILL.md")
	_, order, found := strings.Cut(skill, "按“")
	if !found {
		t.Fatal("intake order is absent")
	}
	order, _, found = strings.Cut(order, "”的顺序受理")
	if !found {
		t.Fatal("intake order is incomplete")
	}
	for _, step := range []string{"需求澄清", "核对需求与方案", "路线草案", "面板或对话选配置", "对话确认启动"} {
		_, remaining, found := strings.Cut(order, step)
		if !found {
			t.Fatalf("intake step %q is missing or out of order", step)
		}
		order = remaining
	}
}

func TestSkillDelegatesAdvancementToCurrentCLI(t *testing.T) {
	skill := readWorktreeFile(t, "SKILL.md")
	assertHasText(t, skill, "主代理只负责需求语义、事实核实、当前问题与改法的说明和真实用户决定")
	assertHasText(t, skill, "程序独占下一步、派发、顺序、轮次、恢复、机械绑定与结果接纳")
	assertHasText(t, skill, "workflow next")
	assertHasText(t, skill, "workflow drive")
	for _, rule := range []string{
		"预检自动保存完整 intake 载荷并公布 `intake` 序号",
		"传入 `intake` 原序号与 `configuration`；无 MCP 工具时可调用既有 `workflow start`",
		"流程内当前 typed Ask 的候选，经程序校验并按当前宿主权限策略接纳",
		"需要用户决定时，主代理只提交用户在对话中明确表达的决定",
		"工具权限跟随当前宿主",
		"宿主 YOLO/bypass 不增加普通许可，也不把子执行弹窗透传回来",
		"上述须专用确认窗口的用户决定不能由宿主自动放行代替",
		"不以模型回包、自动批准 hook 或 NativeRespond 伪造宿主批准",
		"不抄取或重拼已知路径、身份、摘要、全文和收据",
		"配置须至少启用一个节点才能启动",
		"全部节点关闭的选择被拒绝",
	} {
		assertHasText(t, skill, rule)
	}
}
func TestSkillManagedRuleBlockDeclaresIntake(t *testing.T) {
	rule, err := LoadManagedRule(repoRootValidateTest(t))
	if err != nil {
		t.Fatal(err)
	}
	skill := readWorktreeFile(t, "SKILL.md")
	_, body, found := strings.Cut(skill, hostInstructionsStartMarker)
	if !found {
		t.Fatal("managed rule source is absent")
	}
	expected, _, found := strings.Cut(body, hostInstructionsEndMarker)
	if !found {
		t.Fatal("managed rule end is absent")
	}
	if strings.TrimSpace(rule) != strings.TrimSpace(expected) {
		t.Fatal("managed rule differs from its unique skill source")
	}
}
func TestAgentEntrypointUsesSkillAuthority(t *testing.T) {
	configuration := readWorktreeFile(t, "agents/openai.yaml")
	assertHasText(t, configuration, "读取并遵循 SKILL.md")
}
func TestManifestDescriptionStatesModel(t *testing.T) {
	var manifest struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(readWorktreeFile(t, "formal-gates.manifest.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	assertHasText(t, manifest.Description, "on-request formal flow")
	assertHasText(t, manifest.Description, "saved workflow-node selection")
}
func TestInstallPreservesSkillAndManagedRule(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := copyPackageFixture(t)
	project := t.TempDir()
	report, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Targets) != 1 {
		t.Fatalf("installed targets=%d", len(report.Targets))
	}
	target := report.Targets[0]
	for _, relative := range []string{"SKILL.md", "agents/openai.yaml", "formal-gates.manifest.json"} {
		original, err := os.ReadFile(filepath.Join(source, relative))
		if err != nil {
			t.Fatal(err)
		}
		installed, err := os.ReadFile(filepath.Join(target.TargetPath, relative))
		if err != nil {
			t.Fatal(err)
		}
		if string(original) != string(installed) {
			t.Fatalf("installed %s differs from its source", relative)
		}
	}
	expected, err := LoadManagedRule(source)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(target.ManagedRulePath)
	if err != nil {
		t.Fatal(err)
	}
	assertHasText(t, string(installed), hostInstructionsStartMarker)
	assertHasText(t, string(installed), hostInstructionsEndMarker)
	assertHasText(t, string(installed), expected)
}
