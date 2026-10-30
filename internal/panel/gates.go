package panel

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

// GateView is one merged gate as the panel shows it. Content and Revision are
// the exact bytes of the file at Path, the effective layer's file; Layers
// lists every layer holding the ID in ascending precedence. Files proves each
// layer's path and exact byte revision without exposing lower-layer bodies.
type GateView struct {
	ID          string                   `json:"id"`
	Title       string                   `json:"title"`
	Description string                   `json:"description,omitempty"`
	Content     string                   `json:"content"`
	Layer       string                   `json:"layer"`
	Layers      []string                 `json:"layers"`
	Path        string                   `json:"path"`
	Revision    string                   `json:"revision"`
	Merge       bool                     `json:"merge"`
	References  []settings.GateReference `json:"references"`
	Files       map[string]GateFileView  `json:"files"`
}

type GateFileView struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
}

// GateList is the layered gate catalog: every gate, the ordinary candidates a
// configuration can select, the ID pattern and reserved IDs a new gate must
// respect, and each layer's directory.
type GateList struct {
	Gates      []GateView        `json:"gates"`
	Candidates []string          `json:"candidates"`
	Pattern    string            `json:"pattern"`
	Reserved   []string          `json:"reserved"`
	Dirs       map[string]string `json:"dirs"`
}

// GateDeletion reports what a delete left behind: the lower layer whose file
// now supplies the gate, or the configurations whose explicit list lost it.
type GateDeletion struct {
	Fallback  string            `json:"fallback,omitempty"`
	Cleaned   []string          `json:"cleaned,omitempty"`
	Revisions map[string]string `json:"revisions,omitempty"`
}

// errGateChanged marks a gate whose effective layer or file content changed
// since the caller read it.
var errGateChanged = errors.New("已在别处被修改，请重新加载后再试")

func gateRevision(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// gateDirectories resolves each layer over the registered installed package.
func (b Backend) gateDirectories() (map[string]string, error) {
	admission, err := validate.ResolveEngineAdmission(b.Root, b.PackageRoot)
	if err != nil {
		return nil, err
	}
	user, project := settings.GateDirs(b.Root, b.Home)
	return map[string]string{prompts.PackageLayer: filepath.Join(admission.Target, "gates"), prompts.UserLayer: user, prompts.ProjectLayer: project}, nil
}

// gateCatalog loads the layered catalog and each layer's gate directory.
func (b Backend) gateCatalog() (prompts.PromptCatalog, map[string]string, error) {
	dirs, err := b.gateDirectories()
	if err != nil {
		return prompts.PromptCatalog{}, nil, err
	}
	catalog, err := prompts.LoadGateCatalog(filepath.Dir(dirs[prompts.PackageLayer]), b.Root, b.Home, nil)
	return catalog, dirs, err
}

func (b Backend) lockGates() (func(), error) {
	unlockInstall, err := validate.LockInstalledPackage()
	if err != nil {
		return nil, err
	}
	dirs, err := b.gateDirectories()
	if err != nil {
		unlockInstall()
		return nil, err
	}
	unlockGates, err := prompts.LockGateFiles(filepath.Dir(dirs[prompts.PackageLayer]), b.Root, b.Home)
	if err != nil {
		unlockInstall()
		return nil, err
	}
	return func() { unlockGates(); unlockInstall() }, nil
}

// Gates lists the layered catalog with each effective file's bytes.
func (b Backend) Gates() (GateList, error) {
	dirs, err := b.gateDirectories()
	if err != nil {
		return GateList{}, err
	}
	files := map[string]map[string]GateFileView{}
	contents := map[string]string{}
	catalog, err := prompts.LoadGateCatalog(filepath.Dir(dirs[prompts.PackageLayer]), b.Root, b.Home, func(layer, path string, data []byte) {
		id := strings.TrimSuffix(filepath.Base(path), ".md")
		if files[id] == nil {
			files[id] = map[string]GateFileView{}
		}
		files[id][layer] = GateFileView{Path: path, Revision: gateRevision(data)}
		contents[id] = string(data)
	})
	if err != nil {
		return GateList{}, err
	}
	list := GateList{Gates: []GateView{}, Pattern: prompts.IDPattern.String(), Reserved: settings.ReservedGateIDs(), Dirs: dirs}
	references, err := settings.GateReferences(b.Root, b.Home)
	if err != nil {
		return GateList{}, err
	}
	for _, gate := range catalog.Gates {
		list.Gates = append(list.Gates, GateView{
			ID: gate.ID, Title: gateTitle(gate), Description: gate.Description, Content: contents[gate.ID], Layer: gate.Layer, Layers: gate.Layers,
			Path: gate.Path, Revision: files[gate.ID][gate.Layer].Revision, Merge: gate.ID == prompts.MergeGateID,
			References: references[gate.ID],
			Files:      files[gate.ID],
		})
	}
	list.Candidates = slices.DeleteFunc(catalog.RouteCandidates(), func(id string) bool {
		return id == prompts.BlackboxQAID || id == prompts.WhiteboxQAID
	})
	return list, nil
}

// gateTitle is the first level-one Markdown heading, or the ID.
func gateTitle(gate prompts.Gate) string {
	for _, line := range strings.Split(gate.Content, "\n") {
		if title, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok && strings.TrimSpace(title) != "" {
			return strings.TrimSpace(title)
		}
	}
	return gate.ID
}

// CreateGate writes <id>.md into each chosen user or project layer. The ID must
// be an unreserved prompt ID absent from every chosen layer.
func (b Backend) CreateGate(id string, layers []string, content string) (string, error) {
	if !prompts.IDPattern.MatchString(id) {
		return "", fmt.Errorf("门 ID %q 只能由小写字母、数字和单个连字符组成", id)
	}
	if !settings.IsOrdinaryGateID(id) {
		return "", fmt.Errorf("门 ID %q 是内置保留 ID", id)
	}
	if len(layers) == 0 {
		return "", fmt.Errorf("至少选择用户层或项目层之一")
	}
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("门内容不能为空")
	}
	if !utf8.ValidString(content) {
		return "", fmt.Errorf("门内容必须是有效的 UTF-8")
	}
	if _, err := prompts.PromptDescription(content); err != nil {
		return "", err
	}

	release, err := b.lockGates()
	if err != nil {
		return "", err
	}
	defer release()
	catalog, dirs, err := b.gateCatalog()
	if err != nil {
		return "", err
	}
	existing, _ := catalog.Gate(id)
	for i, layer := range layers {
		if layer != prompts.UserLayer && layer != prompts.ProjectLayer || slices.Contains(layers[:i], layer) {
			return "", fmt.Errorf("新建门的层只能是不重复的 user 或 project，收到 %q", layer)
		}
		if slices.Contains(existing.Layers, layer) {
			return "", fmt.Errorf("门 %s 已存在于%s", id, gateLayerName(layer))
		}
	}
	for _, layer := range layers {
		if err := writeGateFile(filepath.Join(dirs[layer], id+".md"), content, true); err != nil {
			return "", err
		}
	}
	layer := prompts.UserLayer
	if slices.Contains(layers, prompts.ProjectLayer) {
		layer = prompts.ProjectLayer
	}
	path, err := filepath.Abs(filepath.Join(dirs[layer], id+".md"))
	if err != nil {
		return "", err
	}
	return path, b.reloadGates()
}

// SaveGate rewrites the resolved file only while source path, effective layer
// and content still match what the caller opened.
func (b Backend) SaveGate(id, layer, path, content, revision string) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("门内容不能为空")
	}
	if !utf8.ValidString(content) {
		return fmt.Errorf("门内容必须是有效的 UTF-8")
	}
	if _, err := prompts.PromptDescription(content); err != nil {
		return err
	}

	release, err := b.lockGates()
	if err != nil {
		return err
	}
	defer release()
	gate, err := b.currentGate(id, layer, path, revision)
	if err != nil {
		return err
	}
	if err := writeGateFile(gate.Path, content, false); err != nil {
		return err
	}
	return b.reloadGates()
}

// DeleteGate binds the opened source and complete layer list before deciding
// fallback or selection cleanup. An affected project's unfinished confirmed run
// protects its final source and effective configuration selection. Last-layer
// cleanup changes only this project's and the shared user's explicit lists.
func (b Backend) DeleteGate(id, layer, path, revision string, layers []string, expected map[string]string) (GateDeletion, error) {
	if len(layers) == 0 {
		return GateDeletion{}, fmt.Errorf("删除门必须携带查看时的完整覆盖层列表")
	}
	if id == prompts.MergeGateID {
		return GateDeletion{}, fmt.Errorf("合并门由分片总任务自动附加，不能删除")
	}
	unlockConfigurations, err := settings.LockConfigurations(b.Root, b.Home)
	if err != nil {
		return GateDeletion{}, err
	}
	defer unlockConfigurations()
	release, err := b.lockGates()
	if err != nil {
		return GateDeletion{}, err
	}
	defer release()
	gate, err := b.currentGate(id, layer, path, revision)
	if err != nil {
		return GateDeletion{}, err
	}
	if !slices.Equal(layers, gate.Layers) {
		return GateDeletion{}, fmt.Errorf("门 %s 的覆盖层或删除后果%w", id, errGateChanged)
	}
	var deletion GateDeletion
	if lower := gate.Layers[:len(gate.Layers)-1]; len(lower) > 0 {
		deletion.Fallback = lower[len(lower)-1]
		if err := b.checkGateDeletion(gate, nil); err != nil {
			return GateDeletion{}, err
		}
	} else {
		references, revisions, err := settings.RemoveGateSelectionsLocked(b.Root, b.Home, id, expected, func(removed map[string][]string) error {
			return b.checkGateDeletion(gate, removed)
		})
		if err != nil {
			return GateDeletion{}, err
		}
		for _, ref := range references {
			deletion.Cleaned = append(deletion.Cleaned, ref.Name)
		}
		deletion.Revisions = revisions
	}
	if err := os.Remove(gate.Path); err != nil {
		return GateDeletion{}, err
	}
	return deletion, b.reloadGates()
}

func (b Backend) currentGate(id, layer, path, revision string) (prompts.Gate, error) {
	if strings.TrimSpace(path) == "" {
		return prompts.Gate{}, fmt.Errorf("门 %s 必须携带打开时的文件路径", id)
	}
	catalog, _, err := b.gateCatalog()
	if err != nil {
		return prompts.Gate{}, err
	}
	gate, ok := catalog.Gate(id)
	if !ok {
		return prompts.Gate{}, fmt.Errorf("门 %s %w", id, errGateChanged)
	}
	if gate.Layer != layer || !vcs.SamePath(gate.Path, path) {
		return prompts.Gate{}, fmt.Errorf("门 %s 的生效来源%w", id, errGateChanged)
	}
	data, err := atomicfile.ReadFile(gate.Path)
	if err != nil {
		return prompts.Gate{}, err
	}
	if gateRevision(data) != revision {
		return prompts.Gate{}, fmt.Errorf("门文件 %s %w", gate.Path, errGateChanged)
	}
	return gate, nil
}

// reloadGates confirms the written layers still load as one catalog.
func (b Backend) reloadGates() error {
	if _, _, err := b.gateCatalog(); err != nil {
		return fmt.Errorf("门文件已写入，但门目录重新加载失败：%w", err)
	}
	return nil
}

// writeGateFile publishes content through a sibling temporary file; create
// links it so an existing file is never replaced.
func writeGateFile(path, content string, create bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".gate-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.WriteString(content)
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	if !create {
		return atomicfile.Replace(temp.Name(), path)
	}
	if err := os.Link(temp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("门文件 %s %w", path, errGateChanged)
		}
		return err
	}
	return nil
}

func (b Backend) checkGateDeletion(gate prompts.Gate, removed map[string][]string) error {
	userGates, _ := settings.GateDirs(b.Root, b.Home)
	roots, err := lifecycle.ProjectRoots(lifecycle.ProjectLocations(userGates))
	if err != nil {
		return err
	}
	registered, err := validate.RegisteredProjectRoots(b.Home)
	if err != nil {
		return err
	}
	roots = append(roots, registered...)
	roots = append(roots, b.Root)
	seen := map[string]bool{}
	for _, root := range roots {
		if seen[root] {
			continue
		}
		seen[root] = true
		entries, err := os.ReadDir(filepath.Join(root, facade.EngineNamespace))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			// Directories without state have no run to protect.
			if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace, entry.Name(), "state.json")); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			if err := facade.CheckRetainedGateDeletion(root, entry.Name(), gate.ID, gate.Path, b.Home, removed); err != nil {
				return err
			}
		}
	}
	return nil
}

func gateLayerName(layer string) string {
	switch layer {
	case prompts.UserLayer:
		return "用户层"
	case prompts.ProjectLayer:
		return "项目层"
	}
	return "内置层"
}
