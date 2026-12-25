//go:build qastructure

package installation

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
	for _, rule := range []string{"用户明确要求走正式流程时使用", "各环节按保存的配置启用", "也用于 formal-gates 自身的对齐、审查、发布、封存、安装和诊断", "普通修改，以及非修改性的提问、解释、诊断和 review，不使用"} {
		assertHasText(t, description, rule)
	}
}
func TestSkillIntakeBodyDeclaresDefaultRemindOnce(t *testing.T) {
	skill := readWorktreeFile(t, "SKILL.md")
	for _, rule := range []string{"默认提醒一次", "检测到复杂需求，建议走 formal-gates 流程", "非修改性的提问、解释、诊断和 review 不触发正式流程", "主代理不得自行触发", "先读取上下文、仓库和既有决定", "只询问影响范围、公开行为、验收或主要架构的实质缺口", "完整明确的需求不反复提问，但须明确说明无待澄清问题", "workflow start --precheck --clarification-complete", "标记当前完整材料的澄清完成，核对程序读出的需求、验收条件和路线，完整原材料与精确 revision 由程序留档供查阅，对话只说明当前实际问题和具体方案", "不粘贴全文、哈希、JSON 审查流水或累计用户评论", "REQ/AC 结构须在本次路线/配置选择前通过校验", "本次真实面板或对话路线/配置选择即为启动决定", "用 MCP `select_intake` 时，选定后由同一次调用启动", "省略 `configuration` 再调用一次 `select_intake`，沿原选择启动", "不再单独要求“确认开始”或启动弹窗", "材料、配置变化使原选择失效时，说明具体原因，重新展示变化并选择", "提出需求、保存或启用配置、历史选择和沉默都不构成本次选择"} {
		assertHasText(t, skill, rule)
	}
	assertHasText(t, readWorktreeFile(t, "references/formal-flow.md"), "不扫描聊天、鉴别回复来源或追加真人确认")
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
	for _, step := range []string{"需求澄清", "核对需求与方案", "路线草案", "面板或对话选择路线/配置并启动"} {
		_, remaining, found := strings.Cut(order, step)
		if !found {
			t.Fatalf("intake step %q is missing or out of order", step)
		}
		order = remaining
	}
}

func TestSkillDelegatesAdvancementToCurrentCLI(t *testing.T) {
	skill := readWorktreeFile(t, "SKILL.md")
	for _, rule := range []string{
		"主代理弄清需求、核实事实、向用户说明当前问题与改法，并转达用户的决定",
		"其余由程序负责：下一步、派发、顺序、轮次、恢复和结果接纳",
		"调用 `drive`，做完它交回的工作项，把结果放进 `reply`，再调用 `drive`",
		"属于用户的只有 `DECISION` 和专用确认窗口里的决定",
		"只在用户明确提出要改变流程时使用",
		"预检自动保存完整受理材料并公布 `intake` 序号",
		"run 已经创建时返回它的当前状态，不会另建", "无 MCP 工具时，选择后调用 `workflow start`",
		"工具权限跟随当前宿主",
		"宿主 YOLO/bypass 不增加普通许可，也不把子执行弹窗透传回来",
		"普通宿主权限放行和 YOLO/bypass 一律不能代替",
		"不以模型回包、自动批准 hook 或 NativeRespond 伪造宿主批准",
		"不抄取或重拼已知路径、身份、摘要、全文和收据",
		"至少启用一个节点才能启动",
	} {
		assertHasText(t, skill, rule)
	}
	assertHasText(t, readWorktreeFile(t, "references/formal-flow.md"), "全部节点关闭，或未启用开发却启用 QA、门或返修的配置会被拒绝")
}
func TestSkillManagedRuleBlockDeclaresIntake(t *testing.T) {
	rule, err := LoadManagedRule(repoRootValidateTest(t))
	if err != nil {
		t.Fatal(err)
	}
	assertHasText(t, rule, "主代理只提交用户已明确表达、能唯一对应当前事项及具体操作的对话决定，不凭消息到达顺序推定授权；提交前用户改口的，以最新明确决定为准。")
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
