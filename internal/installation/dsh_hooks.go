package installation

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
	yaml "gopkg.in/yaml.v3"
)

// DeepSeek Harness (DSH) 没有内置的 hooks.json 协议。安装器使用最小 Cordis
// 插件：在 tools/pre-execute 上调用原生 `formal-gates hook decide`，并把控制
// 服务的确认请求交给当前根代理的 userQuestions 真人 UI。
// 插件文件来自候选包源文件 internal/validate/dsh_plugin.mjs（dshPluginDriver），
// 写在已安装的 skill 目录内，home 级 `cordis.patch.yml` 用相对 specifier
// 引用它。DSH 将插入项的相对路径锚定在 patch 文件所在目录，所以 home patch
// 写 `./skills/...`：任何机器、任何 profile 都会解析回 `$DSH_HOME/skills/...`，
// 不携带用户名或盘符。插件包内的 launcher.json 指向同次安装登记的稳定启动器。
//
// DSH 的 cordis.patch.yml 是机器级（home 级）补丁层，项目目录下的
// cordis.patch.yml 不会被 DSH 自动加载。因此 `--host dsh --scope project`
// 只安装 skill 与宿主指令文件，不写 hook 补丁；需要 hook 集成时安装 global。

const (
	dshPluginEntryID = "formal-gates-dsh"
	dshPluginFileRel = "plugin/formal-gates.mjs"
	dshPluginRelName = "./skills/formal-gates/plugin/formal-gates.mjs"
	dshPatchFileName = "cordis.patch.yml"
)

var dshHookFiles = map[string]func(installTarget) any{
	"plugin/launcher.json": func(target installTarget) any {
		return filepath.ToSlash(targetLauncherPath(target))
	},
}

func dshInstallTargetPaths(home, project, scope, registry string) (base, hookConfig, managedRulePath string, err error) {
	if scope == "global" {
		dshHome, err := dshInstallHome(home, registry)
		if err != nil {
			return "", "", "", err
		}
		return filepath.Join(dshHome, "skills"), filepath.Join(dshHome, dshPatchFileName), filepath.Join(dshHome, "AGENTS.md"), nil
	}
	return filepath.Join(project, ".dsh", "skills"), "", filepath.Join(project, "AGENTS.md"), nil
}

func registeredDSHHome(records []RegistryRecord, home string) (string, error) {
	root := ""
	for _, record := range records {
		if record.Host != "dsh" || record.Scope != "global" || !strings.EqualFold(record.Status, "active") ||
			!vcs.SamePath(record.ProjectRoot, home) || !validRegistryRecord(record) {
			continue
		}
		current := filepath.Dir(filepath.Dir(record.Target))
		if root != "" && !vcs.SamePath(root, current) {
			return "", fmt.Errorf("multiple global DSH installations found; select one with DSH_HOME")
		}
		root = current
	}
	return root, nil
}

// Maintenance follows the installation even when a different DSH program
// becomes available. Only a fresh installation needs native discovery.
func dshInstallHome(home, registry string) (string, error) {
	cli, source, err := host.DSHConfigRoot(home, "", false)
	if err != nil {
		return "", err
	}
	if source == "DSH_HOME" {
		return filepath.Abs(cli)
	}
	doc, err := loadRegistryForCommit(installRegistryPath(InstallOptions{RegistryPath: registry}))
	if err != nil {
		return "", err
	}
	if root, err := registeredDSHHome(doc.Records, home); root != "" || err != nil {
		return root, err
	}
	desktop, _, err := host.DSHConfigRoot(home, "", true)
	if err != nil {
		return "", fmt.Errorf("DSH desktop profile directory: %w", err)
	}
	// HOME can be isolated independently from the process's user configuration.
	rel, err := filepath.Rel(vcs.CanonicalPath(home), vcs.CanonicalPath(desktop))
	if err != nil || !filepath.IsLocal(rel) {
		return cli, nil
	}
	for _, root := range []string{cli, desktop} {
		if isFile(filepath.Join(root, "skills", "formal-gates", "formal-gates.manifest.json")) {
			return root, nil
		}
	}
	native := map[string]string{"dshExecutable": host.Configuration()["dshExecutable"].Default}
	// With the home and profile directories already resolved, the only way to
	// resolve no DSH program is that none is installed: there is no desktop
	// archive, so the CLI home applies.
	resolved, err := settings.Freeze(host.DeepSeek, settings.Effective{Values: settings.Values{Native: native}})
	if err != nil {
		return cli, nil
	}
	if resolved.Values.Native["dshArchive"] != "" {
		return desktop, nil
	}
	return cli, nil
}

func configureDshHook(target installTarget, workingPath string, before []byte) (bool, error) {
	doc, err := parseDshPatch(target.hookConfig, before)
	if err != nil {
		return false, err
	}
	seq := doc.Content[0]
	// DSH 的 home cordis.patch.yml 是 PatchOptions 列表：插件行必须包在
	// `- insert:` 下，否则会被当作"找不到目标 id 的 patch"跳过。这里同时收敛
	// 裸插件行/重复条目，并保留用户已有的其他 patch。id 是安装器自有行，重复安装
	// 直接替换该行，支持相对路径 specifier。
	kept := make([]*yaml.Node, 0, len(seq.Content)+1)
	wrote := false
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			kept = append(kept, item)
			continue
		}
		if insert := dshInsert(item); insert != nil {
			rows := make([]*yaml.Node, 0, len(insert.Content)+1)
			for _, row := range insert.Content {
				if isDshPluginEntry(row) {
					if wrote {
						continue
					}
					rows = append(rows, newDshPluginEntry())
					wrote = true
					continue
				}
				rows = append(rows, row)
			}
			if len(rows) == 0 {
				continue
			}
			insert.Content = rows
			kept = append(kept, item)
			continue
		}
		// 将裸插件行装配为 insert patch。
		if isDshPluginEntry(item) {
			if wrote {
				continue
			}
			kept = append(kept, newDshInsertPatch())
			wrote = true
			continue
		}
		kept = append(kept, item)
	}
	if !wrote {
		kept = append(kept, newDshInsertPatch())
	}
	seq.Content = kept
	return writeDshPatch(workingPath, doc)
}

func removeDshHook(target installTarget) error {
	if strings.TrimSpace(target.hookConfig) == "" {
		return nil
	}
	doc, err := readDshPatch(target.hookConfig)
	if err != nil {
		return err
	}
	if !isFile(target.hookConfig) {
		return nil
	}
	seq := doc.Content[0]
	kept := make([]*yaml.Node, 0, len(seq.Content))
	removed := false
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			kept = append(kept, item)
			continue
		}
		if insert := dshInsert(item); insert != nil {
			rows := make([]*yaml.Node, 0, len(insert.Content))
			for _, row := range insert.Content {
				if isDshPluginEntry(row) {
					removed = true
					continue
				}
				rows = append(rows, row)
			}
			if len(rows) == 0 {
				continue
			}
			insert.Content = rows
			kept = append(kept, item)
			continue
		}
		if isDshPluginEntry(item) {
			removed = true
			continue
		}
		kept = append(kept, item)
	}
	if !removed {
		return nil
	}
	seq.Content = kept
	_, err = writeDshPatch(target.hookConfig, doc)
	return err
}

func hasDshHookRegistration(target installTarget) bool {
	doc, err := readDshPatch(target.hookConfig)
	if err != nil {
		return false
	}
	for _, item := range doc.Content[0].Content {
		if insert := dshInsert(item); insert != nil {
			for _, row := range insert.Content {
				if isDshPluginEntry(row) && dshMappingValue(row, "name") == dshPluginRelName {
					return true
				}
			}
		}
	}
	return false
}

func dshInsert(item *yaml.Node) *yaml.Node {
	insert := dshMappingNode(item, "insert")
	if insert != nil && insert.Kind == yaml.SequenceNode {
		return insert
	}
	return nil
}

func isDshPluginEntry(row *yaml.Node) bool {
	return dshMappingValue(row, "id") == dshPluginEntryID
}

func readDshPatch(path string) (*yaml.Node, error) {
	var data []byte
	if isFile(path) {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	}
	return parseDshPatch(path, data)
}

func parseDshPatch(path string, data []byte) (*yaml.Node, error) {
	empty := &yaml.Node{
		Kind: yaml.DocumentNode,
		Content: []*yaml.Node{{
			Kind: yaml.SequenceNode,
			Tag:  "!!seq",
		}},
	}
	if strings.TrimSpace(string(data)) == "" {
		return empty, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("existing DSH patch config is not valid YAML; refusing to touch it: %s", path)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("existing DSH patch config must be a top-level YAML sequence; refusing to touch it: %s", path)
	}
	return &doc, nil
}

func writeDshPatch(path string, doc *yaml.Node) (bool, error) {
	seq := doc.Content[0]
	if len(seq.Content) == 0 {
		// DSH 把空文件/纯注释文件视为解析失败；不存在才是合法的"无补丁"状态。
		if err := os.Remove(path); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return false, err
	}
	if err := encoder.Close(); err != nil {
		return false, err
	}
	before, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err == nil && bytes.Equal(before, buf.Bytes()) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func dshMappingValue(mapping *yaml.Node, key string) string {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return ""
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return strings.TrimSpace(mapping.Content[i+1].Value)
		}
	}
	return ""
}

func dshMappingNode(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func newDshPluginEntry() *yaml.Node {
	config := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	config.Content = append(config.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "dshHome"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!js", Value: "dshHomePath()"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "provider"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "deepseek-harness"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "timeoutMs"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "30000"})
	entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	entry.Content = yamlPairs("id", dshPluginEntryID, "name", dshPluginRelName)
	entry.Content = append(entry.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "config"}, config)
	return entry
}

func newDshInsertPatch() *yaml.Node {
	insert := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	insert.Content = []*yaml.Node{newDshPluginEntry()}
	patch := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	patch.Content = append(patch.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "insert"}, insert)
	return patch
}

func yamlPairs(pairs ...string) []*yaml.Node {
	content := make([]*yaml.Node, 0, len(pairs))
	for _, value := range pairs {
		content = append(content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
	}
	return content
}
