package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

func TestPanelDeleteGateCleansHiddenConfigurations(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, _ := gateFixture(t)
	putJSON(t, userConfigPath(b.Home), `{"capacity":7,"configurations":{"Same":{"qaModes":["whitebox"],"gates":["custom","quality"],"roundLimits":{"repair":5}},"Hidden":{"qaModes":[],"gates":["custom"]}}}`)
	putJSON(t, projectConfigPath(b.Root), `{"capacity":9,"configurations":{"Same":{"qaModes":[],"gates":["custom"]},"Hidden":{"qaModes":[]},"All":{"qaModes":[]}}}`)
	gate := mustGate(t, b, "custom")
	if !reflect.DeepEqual(gate.References, []settings.GateReference{{Name: "Hidden", Scope: "user"}, {Name: "Same", Scope: "user"}, {Name: "Same", Scope: "project"}}) {
		t.Fatalf("physical references = %+v", gate.References)
	}
	deletion, err := b.DeleteGate(gate.ID, gate.Layer, gate.Path, gate.Revision, gate.Layers, panelRevisions(t, b))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(deletion.Cleaned)
	if !slices.Equal(deletion.Cleaned, []string{"Hidden", "Same", "Same"}) {
		t.Fatalf("cleaned = %v", deletion.Cleaned)
	}
	for _, path := range []string{userConfigPath(b.Home), projectConfigPath(b.Root)} {
		var raw struct {
			Configurations map[string]settings.Configuration `json:"configurations"`
		}
		if err := json.Unmarshal([]byte(readText(t, path)), &raw); err != nil {
			t.Fatal(err)
		}
		for name, config := range raw.Configurations {
			if config.Gates != nil && slices.Contains(*config.Gates, "custom") {
				t.Errorf("%s / %s still selects custom: %v", path, name, *config.Gates)
			}
		}
	}
	for path, want := range map[string]string{
		userConfigPath(b.Home):    `{"capacity":7,"configurations":{"Same":{"qaModes":["whitebox"],"gates":["quality"],"roundLimits":{"repair":5}},"Hidden":{"qaModes":[],"gates":[]}}}`,
		projectConfigPath(b.Root): `{"capacity":9,"configurations":{"Same":{"qaModes":[],"gates":[]},"Hidden":{"qaModes":[]},"All":{"qaModes":[]}}}`,
	} {
		var actual, expected any
		if err := json.Unmarshal([]byte(readText(t, path)), &actual); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual, expected) {
			t.Errorf("%s = %s; want %s", path, readText(t, path), want)
		}
	}
}

func useGlobalGateFixture(t *testing.T, b Backend) {
	t.Helper()
	// A global fixture serves two project roots from the same package and
	// user gate directories.
	for _, name := range []string{"registry.json", "registry.json.bootstrap.json"} {
		path := filepath.Join(b.Home, ".formal-gates", name)
		var doc map[string]any
		if err := json.Unmarshal([]byte(readText(t, path)), &doc); err != nil {
			t.Fatal(err)
		}
		for _, item := range doc["records"].([]any) {
			record := item.(map[string]any)
			record["scope"] = "global"
			record["projectRoot"] = b.Home
			record["stateRoot"] = filepath.Join(b.Home, ".gates")
			record["resourceRoot"] = filepath.Join(b.Home, ".formal-gates-resources")
			canonical := record["canonicalPaths"].(map[string]any)
			for _, key := range []string{"projectRoot", "stateRoot", "resourceRoot"} {
				canonical[key] = record[key]
			}
		}
		putJSON(t, path, mustJSON(t, doc))
	}
}

func TestPanelConcurrentGateSavesRejectStaleRevision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, _ := gateFixture(t)
	useGlobalGateFixture(t, b)
	otherPanel := Backend{Root: t.TempDir(), Home: b.Home}
	if _, err := b.CreateGate("shared", []string{"user"}, "# 共享门\n"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"complexity-gate", "shared"} {
		t.Run(id, func(t *testing.T) {
			gate := mustGate(t, b, id)
			if other := mustGate(t, otherPanel, id); other.Path != gate.Path || other.Revision != gate.Revision {
				t.Fatalf("projects do not share the same gate: %+v, %+v", gate, other)
			}
			type result struct {
				content string
				err     error
			}
			start := make(chan struct{})
			results := make(chan result, 2)
			for i, panel := range []Backend{b, otherPanel} {
				go func(panel Backend, content string) {
					<-start
					results <- result{content, panel.SaveGate(gate.ID, gate.Layer, gate.Path, content, gate.Revision)}
				}(panel, []string{"# 一号编辑\n", "# 二号编辑\n"}[i])
			}
			close(start)
			var accepted string
			conflicts := 0
			for i := 0; i < 2; i++ {
				r := <-results
				if r.err == nil {
					if accepted != "" {
						t.Fatal("both saves accepted the same revision")
					}
					accepted = r.content
				} else if errors.Is(r.err, errGateChanged) {
					conflicts++
				} else {
					t.Fatalf("save = %v", r.err)
				}
			}
			if accepted == "" || conflicts != 1 || readText(t, gate.Path) != accepted {
				t.Fatalf("accepted=%q conflicts=%d final=%q", accepted, conflicts, readText(t, gate.Path))
			}
		})
	}
}

func TestPanelGateWritesRejectChangedEffectiveLayerWithIdenticalBytes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	content := "# 同样的正文\n"
	if _, err := b.CreateGate("layered", []string{"user"}, content); err != nil {
		t.Fatal(err)
	}
	opened := mustGate(t, b, "layered")
	if _, err := b.CreateGate("layered", []string{"project"}, content); err != nil {
		t.Fatal(err)
	}
	if current := mustGate(t, b, "layered"); current.Revision != opened.Revision || current.Layer != "project" {
		t.Fatalf("identical-byte override = %+v", current)
	}
	if err := b.SaveGate(opened.ID, opened.Layer, opened.Path, "# 改写\n", opened.Revision); !errors.Is(err, errGateChanged) {
		t.Fatalf("stale source save = %v", err)
	}
	if _, err := b.DeleteGate(opened.ID, opened.Layer, opened.Path, opened.Revision, opened.Layers, panelRevisions(t, b)); !errors.Is(err, errGateChanged) {
		t.Fatalf("stale source delete = %v", err)
	}
	for _, layer := range []string{"user", "project"} {
		if got := readText(t, filepath.Join(dirs[layer], "layered.md")); got != content {
			t.Fatalf("%s file changed: %q", layer, got)
		}
	}
}

// gateFixture registers the fixture install and layers gates over its package:
// quality in user and project, custom only in project.
func gateFixture(t *testing.T) (Backend, string, map[string]string) {
	t.Helper()
	home := panelHome(t)
	root := t.TempDir()
	admission := registeredPanelInstall(t, root, home)
	user, project := settings.GateDirs(root, home)
	dirs := map[string]string{"package": filepath.Join(admission.Target, "gates"), "user": user, "project": project}
	putJSON(t, filepath.Join(dirs["package"], "quality.md"), "# 内置质量门\n")
	putJSON(t, filepath.Join(user, "quality.md"), "# 用户质量门\n\n用户层内容。\n")
	putJSON(t, filepath.Join(project, "quality.md"), "# 项目质量门\n\n项目层内容。\n")
	putJSON(t, filepath.Join(project, "custom.md"), "只有正文，没有标题。\n")
	return Backend{Root: root, Home: home}, admission.Target, dirs
}

func listedGate(t *testing.T, b Backend, id string) (GateView, bool) {
	t.Helper()
	list, err := b.Gates()
	if err != nil {
		t.Fatal(err)
	}
	for _, gate := range list.Gates {
		if gate.ID == id {
			return gate, true
		}
	}
	return GateView{}, false
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPanelGatesListMergedLayersWithFileRevisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	list, err := b.Gates()
	if err != nil {
		t.Fatal(err)
	}
	if list.Dirs["package"] != dirs["package"] || list.Dirs["user"] != dirs["user"] || list.Dirs["project"] != dirs["project"] {
		t.Fatalf("dirs = %v, want %v", list.Dirs, dirs)
	}
	quality, _ := listedGate(t, b, "quality")
	wantPath := filepath.Join(dirs["project"], "quality.md")
	if quality.Layer != "project" || !slices.Equal(quality.Layers, []string{"package", "user", "project"}) || quality.Path != wantPath {
		t.Fatalf("quality = %+v", quality)
	}
	if quality.Title != "项目质量门" || quality.Content != "# 项目质量门\n\n项目层内容。\n" || quality.Revision != gateRevision([]byte(quality.Content)) {
		t.Fatalf("quality content = %+v", quality)
	}
	custom, _ := listedGate(t, b, "custom")
	if custom.Title != "custom" || custom.Layer != "project" || !slices.Equal(custom.Layers, []string{"project"}) {
		t.Fatalf("custom = %+v", custom)
	}
	merge, _ := listedGate(t, b, "merge-gate")
	if !merge.Merge || merge.Layer != "package" || quality.Merge {
		t.Fatalf("merge flag: merge=%+v quality=%v", merge, quality.Merge)
	}
	if slices.Contains(list.Candidates, "merge-gate") || slices.Contains(list.Candidates, "blackbox") || !slices.Contains(list.Candidates, "custom") || !slices.Contains(list.Candidates, "complexity-gate") {
		t.Fatalf("candidates = %v", list.Candidates)
	}
	if !slices.Contains(list.Reserved, "merge-gate") || !slices.Contains(list.Reserved, "whitebox") {
		t.Fatalf("reserved = %v", list.Reserved)
	}
}

func TestPanelCreateGateWritesEachChosenLayer(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	if _, err := b.CreateGate("security-review", []string{"project"}, "# 安全审查\n\n检查输入。\n"); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, filepath.Join(dirs["project"], "security-review.md")); got != "# 安全审查\n\n检查输入。\n" {
		t.Fatalf("project file = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dirs["user"], "security-review.md")); !os.IsNotExist(err) {
		t.Fatalf("unchosen user layer written: %v", err)
	}
	if _, err := b.CreateGate("docs-gate", []string{"user", "project"}, "# 文档门\n"); err != nil {
		t.Fatal(err)
	}
	for _, layer := range []string{"user", "project"} {
		if got := readText(t, filepath.Join(dirs[layer], "docs-gate.md")); got != "# 文档门\n" {
			t.Fatalf("%s file = %q", layer, got)
		}
	}
	docs, _ := listedGate(t, b, "docs-gate")
	if docs.Layer != "project" || !slices.Equal(docs.Layers, []string{"user", "project"}) {
		t.Fatalf("docs-gate = %+v", docs)
	}
	// A new user-layer file over a package gate overrides it.
	if _, err := b.CreateGate("complexity-gate", []string{"user"}, "# 我的复杂度门\n"); err != nil {
		t.Fatal(err)
	}
	complexity, _ := listedGate(t, b, "complexity-gate")
	if complexity.Layer != "user" || !slices.Equal(complexity.Layers, []string{"package", "user"}) || complexity.Title != "我的复杂度门" {
		t.Fatalf("complexity-gate = %+v", complexity)
	}

	for name, attempt := range map[string]struct {
		id     string
		layers []string
		body   string
	}{
		"uppercase id":           {"Bad_ID", []string{"project"}, "x"},
		"reserved qa id":         {"blackbox", []string{"project"}, "x"},
		"merge gate id":          {"merge-gate", []string{"user"}, "x"},
		"exists in chosen layer": {"custom", []string{"user", "project"}, "x"},
		"no layer":               {"fresh", nil, "x"},
		"package layer":          {"fresh", []string{"package"}, "x"},
		"blank content":          {"fresh", []string{"project"}, " \n\t"},
	} {
		if _, err := b.CreateGate(attempt.id, attempt.layers, attempt.body); err == nil {
			t.Fatalf("%s: create accepted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dirs["user"], "custom.md")); !os.IsNotExist(err) {
		t.Fatalf("rejected duplicate wrote its other layer: %v", err)
	}
	if _, ok := listedGate(t, b, "fresh"); ok {
		t.Fatal("rejected create left a gate")
	}
}

func TestPanelSaveGateWritesEffectiveLayerAgainstItsRevision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	quality, _ := listedGate(t, b, "quality")
	if err := b.SaveGate("quality", quality.Layer, quality.Path, "# 项目质量门\n\n改过的内容。\n", quality.Revision); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, filepath.Join(dirs["project"], "quality.md")); got != "# 项目质量门\n\n改过的内容。\n" {
		t.Fatalf("project file = %q", got)
	}
	if got := readText(t, filepath.Join(dirs["user"], "quality.md")); got != "# 用户质量门\n\n用户层内容。\n" {
		t.Fatalf("lower user file changed: %q", got)
	}
	// The revision read before the save is stale now.
	err := b.SaveGate("quality", quality.Layer, quality.Path, "# 覆盖\n", quality.Revision)
	if !errors.Is(err, errGateChanged) {
		t.Fatalf("stale save = %v", err)
	}
	if got := readText(t, filepath.Join(dirs["project"], "quality.md")); got != "# 项目质量门\n\n改过的内容。\n" {
		t.Fatalf("stale save wrote %q", got)
	}

	// A package gate is edited in the installed package and admission still
	// resolves afterwards.
	complexity, _ := listedGate(t, b, "complexity-gate")
	if err := b.SaveGate("complexity-gate", complexity.Layer, complexity.Path, "# 复杂度门\n\n内置改写。\n", complexity.Revision); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, filepath.Join(dirs["package"], "complexity-gate.md")); got != "# 复杂度门\n\n内置改写。\n" {
		t.Fatalf("package file = %q", got)
	}
	if err := b.SaveGate("custom", "project", mustGate(t, b, "custom").Path, "   ", mustGate(t, b, "custom").Revision); err == nil {
		t.Fatal("blank save accepted")
	}
}

func mustGate(t *testing.T, b Backend, id string) GateView {
	t.Helper()
	gate, ok := listedGate(t, b, id)
	if !ok {
		t.Fatalf("gate %s missing", id)
	}
	return gate
}

func storedGates(t *testing.T, b Backend) map[string]*[]string {
	t.Helper()
	_, options, err := settings.LoadConfigurations(b.Root, b.Home)
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]*[]string{}
	for _, option := range options {
		stored[option.Name] = option.Configuration.Gates
	}
	return stored
}

func TestPanelDeleteGateFallsBackOrDropsItFromConfigurations(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	for scope, configurations := range map[string]map[string]settings.Configuration{
		"user":    {"个人": {Gates: &[]string{"custom"}}},
		"project": {"工作": {Gates: &[]string{"quality", "custom"}}, "全部": {}},
	} {
		for name, configuration := range configurations {
			if _, err := settings.WriteConfiguration(b.Root, b.Home, scope, name, configuration, false, nil); err != nil {
				t.Fatal(err)
			}
		}
	}

	// The project quality file goes; the user file supplies the gate and the
	// configurations keep selecting it.
	quality := mustGate(t, b, "quality")
	deletion, err := b.DeleteGate("quality", "project", quality.Path, quality.Revision, quality.Layers, panelRevisions(t, b))
	if err != nil || deletion.Fallback != "user" || len(deletion.Cleaned) != 0 {
		t.Fatalf("fallback delete = %+v %v", deletion, err)
	}
	if _, err := os.Stat(filepath.Join(dirs["project"], "quality.md")); !os.IsNotExist(err) {
		t.Fatalf("project quality file remains: %v", err)
	}
	if quality := mustGate(t, b, "quality"); quality.Layer != "user" || quality.Title != "用户质量门" {
		t.Fatalf("fallback gate = %+v", quality)
	}
	if gates := storedGates(t, b)["工作"]; gates == nil || !slices.Equal(*gates, []string{"quality", "custom"}) {
		t.Fatalf("fallback changed configuration: %v", gates)
	}

	// Stale overlay revisions refuse the last-layer delete without writing.
	beforeUser, beforeProject := overlayBytes(t, b.Root, b.Home)
	custom := mustGate(t, b, "custom")
	if _, err := b.DeleteGate("custom", "project", custom.Path, custom.Revision, custom.Layers, map[string]string{"user": "stale", "project": "stale"}); err == nil || !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("stale overlay delete = %v", err)
	}
	afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
	if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) {
		t.Fatal("stale overlay delete changed configurations")
	}
	if _, ok := listedGate(t, b, "custom"); !ok {
		t.Fatal("stale overlay delete removed the gate")
	}

	// custom lives only in the project layer: deleting it drops it from both
	// overlays' explicit lists and leaves the all-gates configuration alone.
	deletion, err = b.DeleteGate("custom", "project", custom.Path, custom.Revision, custom.Layers, panelRevisions(t, b))
	if err != nil || deletion.Fallback != "" {
		t.Fatalf("last-layer delete = %+v %v", deletion, err)
	}
	slices.Sort(deletion.Cleaned)
	if !slices.Equal(deletion.Cleaned, []string{"个人", "工作"}) {
		t.Fatalf("cleaned = %v", deletion.Cleaned)
	}
	stored := storedGates(t, b)
	if stored["个人"] == nil || len(*stored["个人"]) != 0 {
		t.Fatalf("user configuration gates = %v", stored["个人"])
	}
	if stored["工作"] == nil || !slices.Equal(*stored["工作"], []string{"quality"}) {
		t.Fatalf("project configuration gates = %v", stored["工作"])
	}
	if stored["全部"] != nil {
		t.Fatalf("all-gates configuration changed: %v", *stored["全部"])
	}
	if _, ok := listedGate(t, b, "custom"); ok {
		t.Fatal("deleted gate still listed")
	}

	// Package gates delete too; merge-gate never does.
	complexity := mustGate(t, b, "complexity-gate")
	if _, err := b.DeleteGate("complexity-gate", "package", complexity.Path, complexity.Revision, complexity.Layers, panelRevisions(t, b)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dirs["package"], "complexity-gate.md")); !os.IsNotExist(err) {
		t.Fatalf("package file remains: %v", err)
	}
	merge := mustGate(t, b, "merge-gate")
	if _, err := b.DeleteGate("merge-gate", "package", merge.Path, merge.Revision, merge.Layers, panelRevisions(t, b)); err == nil {
		t.Fatal("merge-gate delete accepted")
	}
	if _, ok := listedGate(t, b, "merge-gate"); !ok {
		t.Fatal("refused merge-gate delete removed it")
	}
}

func TestPanelHTTPGateWritesCarryRevisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	server, host, token := panelHTTPServer(t, b)
	post := func(body string) int {
		t.Helper()
		var payload map[string]any
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		payload["root"] = b.Root
		response := panelPost(t, server, host, token, "/api/gates", mustJSON(t, payload))
		response.Body.Close()
		return response.StatusCode
	}
	if status := post(`{"operation":"create","id":"api-gate","layers":["project"],"content":"# 接口门\n"}`); status != http.StatusOK {
		t.Fatalf("create = %d", status)
	}
	if status := post(`{"operation":"create","id":"api-gate","layers":["project"],"content":"# 再来\n"}`); status != http.StatusBadRequest {
		t.Fatalf("duplicate create = %d", status)
	}
	revision := mustGate(t, b, "api-gate").Revision
	path := mustJSON(t, mustGate(t, b, "api-gate").Path)
	if status := post(`{"operation":"save","id":"api-gate","layer":"project","path":` + path + `,"content":"# 接口门\n\n改。\n","revision":"stale"}`); status != http.StatusConflict {
		t.Fatalf("stale save = %d", status)
	}
	if status := post(`{"operation":"save","id":"api-gate","layer":"project","path":` + path + `,"content":"# 接口门\n\n改。\n","revision":"` + revision + `"}`); status != http.StatusOK {
		t.Fatalf("save = %d", status)
	}
	if got := readText(t, filepath.Join(dirs["project"], "api-gate.md")); got != "# 接口门\n\n改。\n" {
		t.Fatalf("saved file = %q", got)
	}
	revision = mustGate(t, b, "api-gate").Revision
	if status := post(`{"operation":"delete","id":"api-gate","layer":"project","revision":"` + revision + `"}`); status != http.StatusBadRequest {
		t.Fatalf("delete without overlay revisions = %d", status)
	}
	if status := post(`{"operation":"delete","id":"api-gate","layer":"project","path":` + path + `,"layers":["project"],"revision":"` + revision + `","expected":` + mustJSON(t, panelRevisions(t, b)) + `}`); status != http.StatusOK {
		t.Fatalf("delete = %d", status)
	}
	if status := post(`{"operation":"rename","id":"quality"}`); status != http.StatusBadRequest {
		t.Fatalf("unknown operation = %d", status)
	}
	request, err := http.NewRequest("POST", server.URL+"/api/gates", strings.NewReader(`{"operation":"create","id":"x","layers":["project"],"content":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "http://"+host)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("tokenless create = %d", response.StatusCode)
	}
	if _, ok := listedGate(t, b, "x"); ok {
		t.Fatal("tokenless create wrote")
	}
}

func TestPanelGateAPIRejectsReservedIDsWithoutWritingLayers(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, dirs := gateFixture(t)
	server, host, token := panelHTTPServer(t, b)
	list, err := b.Gates()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(list.Reserved, settings.ReservedGateIDs()) || !slices.Contains(list.Reserved, "merge") {
		t.Fatalf("public creation contract = %v", list.Reserved)
	}
	before := map[string]string{}
	for _, id := range settings.ReservedGateIDs() {
		if path := filepath.Join(dirs["package"], id+".md"); id == "merge-gate" {
			before[path] = readText(t, path)
		}
		response := panelPost(t, server, host, token, "/api/gates", mustJSON(t, map[string]any{
			"root": b.Root, "operation": "create", "id": id, "layers": []string{"user", "project"}, "content": "# Reserved\n",
		}))
		response.Body.Close()
		if response.StatusCode != http.StatusBadRequest {
			t.Fatalf("create %s = %d", id, response.StatusCode)
		}
		for _, layer := range []string{"user", "project"} {
			if _, err := os.Stat(filepath.Join(dirs[layer], id+".md")); !os.IsNotExist(err) {
				t.Fatalf("rejected %s wrote %s: %v", id, layer, err)
			}
		}
	}
	for path, content := range before {
		if readText(t, path) != content {
			t.Fatalf("reserved creation changed legitimate merge gate %s", path)
		}
	}
	response := panelPost(t, server, host, token, "/api/gates", mustJSON(t, map[string]any{"root": b.Root, "operation": "create", "id": "docs", "layers": []string{"project"}, "content": "# Documentation\n"}))
	response.Body.Close()
	if response.StatusCode != http.StatusOK || readText(t, filepath.Join(dirs["project"], "docs.md")) != "# Documentation\n" {
		t.Fatalf("ordinary create = %d", response.StatusCode)
	}
}

func registeredPanelInstall(t *testing.T, root, home string) *facade.Admission {
	t.Helper()
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	name := "formal-gates"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	launcher := filepath.Join(home, "stable", name)
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	report, err := validate.Install(validate.InstallOptions{Source: source, Host: "codex", Scope: "global", RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true})
	if err != nil {
		t.Fatalf("install fixture: %v", err)
	}
	if len(report.Targets) != 1 {
		t.Fatalf("installation targets: %+v", report.Targets)
	}
	original := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() { os.Args[0] = original })
	return &facade.Admission{Target: report.Targets[0].TargetPath, Root: root, RegistryPath: registry, Provider: "codex"}
}

// TestPanelGateHTTPUsesTheWindowProject exercises the real service protocol
// with two roots sharing one registered installation and one user directory.
func TestPanelGateHTTPUsesTheWindowProject(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, _ := gateFixture(t)
	useGlobalGateFixture(t, b)
	other := Backend{Root: t.TempDir(), Home: b.Home}
	server, host, token := panelHTTPServer(t, b)
	post := func(root string, body map[string]any) int {
		t.Helper()
		body["root"] = root
		response := panelPost(t, server, host, token, "/api/gates", mustJSON(t, body))
		defer response.Body.Close()
		return response.StatusCode
	}
	for _, entry := range []struct{ root, content string }{{b.Root, "# Project A\n"}, {other.Root, "# Project B\n"}} {
		if status := post(entry.root, map[string]any{"operation": "create", "id": "isolated", "layers": []string{"project"}, "content": entry.content}); status != http.StatusOK {
			t.Fatalf("create %s: %d", entry.root, status)
		}
	}
	gateA, gateB := mustGate(t, b, "isolated"), mustGate(t, other, "isolated")
	if gateA.Path == gateB.Path || gateA.Content == gateB.Content {
		t.Fatalf("project contexts crossed: %+v %+v", gateA, gateB)
	}
	save := func(revision, content string) int {
		return post(b.Root, map[string]any{"operation": "save", "id": gateA.ID, "layer": gateA.Layer, "path": gateA.Path, "revision": revision, "content": content})
	}
	if status := save(gateA.Revision, "# Changed A\n"); status != http.StatusOK {
		t.Fatalf("save A: %d", status)
	}
	if status := save(gateA.Revision, "# Stale\n"); status != http.StatusConflict {
		t.Fatalf("stale save: %d", status)
	}
	if got := mustGate(t, b, "isolated").Content; got != "# Changed A\n" {
		t.Fatalf("A content %q", got)
	}
	if got := mustGate(t, other, "isolated").Content; got != "# Project B\n" {
		t.Fatalf("B content %q", got)
	}
}

func TestPanelGateEditOnNativeInstalledRuntime(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(home, "stable", "formal-gates.exe")
	if runtime.GOOS != "windows" {
		launcher = strings.TrimSuffix(launcher, ".exe")
	}
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	report, err := validate.Install(validate.InstallOptions{Source: source, Host: "codex", Scope: "global", RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Targets) != 1 {
		t.Fatalf("installation targets: %+v", report.Targets)
	}
	before, err := validate.LoadRegistry(registry)
	if err != nil || len(before.Records) != 1 || before.Records[0].RuntimeDigest == "" {
		t.Fatalf("installed runtime identity: %+v %v", before, err)
	}
	old := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() { os.Args[0] = old })
	backend := Backend{Root: root, Home: home}
	gate := mustGate(t, backend, "complexity-gate")
	content := gate.Content + "\nUser-edited gate text.\n"
	if err := backend.SaveGate(gate.ID, gate.Layer, gate.Path, content, gate.Revision); err != nil {
		t.Fatal(err)
	}
	current := mustGate(t, backend, gate.ID)
	if current.Content != content {
		t.Fatalf("installed gate content = %q", current.Content)
	}
	if _, err := validate.ResolveEngineAdmission(root, "", registry); err != nil {
		t.Fatalf("edited gate made installation unregistered: %v", err)
	}
	after, err := validate.LoadRegistry(registry)
	if err != nil || after.Records[0].RuntimeDigest != before.Records[0].RuntimeDigest {
		t.Fatalf("gate edit changed runtime identity: %+v %v", after, err)
	}
}

func TestPanelRetainedRunBlocksSharedGateDeletion(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	if _, err := host.Lookup(facade.DefaultProvider); err != nil {
		descriptor, lookupErr := host.Lookup(host.Default)
		if lookupErr != nil {
			t.Fatal(lookupErr)
		}
		descriptor.ID, descriptor.Aliases = facade.DefaultProvider, nil
		if err := host.Register(&descriptor); err != nil {
			t.Fatal(err)
		}
	}
	rootA := t.TempDir()
	registeredPanelInstall(t, rootA, home)
	panel := Backend{Root: rootA, Home: home}
	if _, err := panel.CreateGate("quality", []string{"user"}, "# Shared gate\n"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, "zcode")
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement)
	putJSON(t, filepath.Join(root, "app.go"), "package main\nfunc main() {}\n")
	if _, err := settings.SaveConfiguration(root, home, "project", "工作", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "工作", nil, func(c *settings.Configuration) error {
		gates := []string{"quality"}
		c.Gates = &gates
		c.SetFlowNodeEnabled("product-review", false)
		c.SetFlowNodeEnabled("start-readiness", false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	panelGit(t, root, "init", "-q")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", ".")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "init")
	base := panelGit(t, root, "rev-parse", "HEAD")
	admission, _ := panelAdmission(t, root, "retained-panel", facade.DefaultProvider)
	f, run, err := startPanelRun(t, facade.StartOptions{Root: root, Configuration: "工作", Request: facade.StartRequest{RunID: "retained", Provider: facade.DefaultProvider, VCS: "git", BaseSnapshot: base, DefinitionSource: facade.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")}, Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var action string
	for id := range run.PendingActions {
		action = id
	}
	receipt, err := protocol.NewSpawnReceiptEvent("fixture-spawn", action, facade.DefaultProvider, action, protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err = f.Submit(receipt); err != nil {
		t.Fatal(err)
	}
	plan := &protocol.GranularityReview{Reason: "A single command delivery", VerificationTier: "FINAL", Batches: []protocol.DevelopmentBatch{{ID: "command", RequirementPoints: []string{"REQ-001"}, Subtasks: []protocol.DevelopmentSubtask{{ID: "input", Description: "Implement command"}}, Deliverable: "Validated input", PublicEntry: "app run", Artifacts: []string{"app.go"}, Interfaces: "Command input", StateBoundary: "No durable state", Risk: "Invalid input", DoD: []protocol.DevelopmentCriterion{{ID: "contract", Description: "Valid and invalid inputs work"}}, Checks: []protocol.DevelopmentCheck{{ID: "build", Purpose: protocol.CheckFullBuild, Command: "go build ./..."}}, Rollback: "Revert", Recovery: "Retry", Handoff: "Record", ContextCost: "One command"}}}
	raw, err := os.ReadFile(run.WorkerMaterials[action].Path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(raw, &material); err != nil {
		t.Fatal(err)
	}
	plan.Batches[0].RequirementPoints = requirement.PointIDs(material.Input.RequirementPoints)
	result := protocol.Event{ID: "fixture-result", Kind: protocol.KindWorkerResult, Result: &protocol.WorkerResultPayload{ActionID: action, Provider: facade.DefaultProvider, Outcome: protocol.OutcomePass, PayloadDigest: "fixture-result-digest", Validation: &protocol.ValidationResult{Binding: run.ValidationInputs[action].Binding, Status: "PASS", GranularityReview: plan}}}
	if accepted, next, submitErr := f.Submit(result); submitErr != nil {
		t.Fatal(submitErr)
	} else {
		if accepted.Status != "ACCEPTED" {
			t.Fatalf("plan result: %+v", accepted)
		}
		run = next
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	topologyRequest, err := protocol.NewRequestEvent("fixture-topology", protocol.ControlConfirmTopology, protocol.AskOption{ID: "no-split", Label: "no-split"})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, next, err := f.Submit(topologyRequest); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("topology request: %+v %v", accepted, err)
	} else {
		run = next
	}

	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "no-split", Reason: "single command"})
	if err != nil {
		t.Fatal(err)
	}
	run = concurrentGateDeletionAndControl(t, panel, f, candidate, "retained")
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err = f.PrepareControl(facade.ControlInput{Request: protocol.ControlSelectRoute})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, next, err := f.SubmitControl(candidate, nil); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("route request: %+v %v", accepted, err)
	} else {
		run = next
	}

	candidate, err = f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, next, err := f.SubmitConversationControl(candidate); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("route choice: %+v %v", accepted, err)
	} else {
		run = next
	}
	if !run.Review.RouteConfirmed {
		t.Fatalf("route not confirmed: %+v", run.Review)
	}
	if !slices.Contains(run.Review.SelectedGates, "quality") {
		t.Fatalf("shared gate not selected: %+v", run.Review.SelectedGates)
	}
	moved := admission.Target + "-uninstalled"
	if err := os.Rename(admission.Target, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(moved, admission.Target) })
	gate := mustGate(t, panel, "quality")
	beforeConfig := readText(t, projectConfigPath(root))
	server, hostName, token := panelHTTPServer(t, panel)
	response := panelPost(t, server, hostName, token, "/api/gates", mustJSON(t, map[string]any{
		"root": rootA, "operation": "delete", "id": gate.ID, "layer": gate.Layer,
		"path": gate.Path, "revision": gate.Revision, "layers": gate.Layers, "expected": panelRevisions(t, panel),
	}))
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode == http.StatusOK || !strings.Contains(string(body), "retained") {
		t.Fatalf("deletion allowed or wrong error: status %d body %s", response.StatusCode, body)
	}
	if got := readText(t, gate.Path); got != "# Shared gate\n" {
		t.Fatalf("blocked deletion changed gate: %q", got)
	}
	if got := readText(t, projectConfigPath(root)); got != beforeConfig {
		t.Fatal("blocked deletion changed retained run configuration")
	}
}

// Metadata errors must leave both layers and configuration selections usable.
func TestPanelGateMetadataRejectedBeforePublishing(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, content := range []string{
		"---\ndescription: [\n---\n# Gate\n",
		" \n\t---\ndescription: [\n---\n# Gate\n",
		"\r\n ---\r\ndescription: [\r\n---\r\n# Gate\r\n",
		"---\ndescription: [one, two]\n---\n# Gate\n",
		"---\n简介: {text: value}\n---\n# Gate\n",
	} {
		t.Run(fmt.Sprintf("%q", content), func(t *testing.T) {
			b, _, dirs := gateFixture(t)
			putJSON(t, userConfigPath(b.Home), `{"configurations":{"User":{"gates":["quality"]}}}`)
			putJSON(t, projectConfigPath(b.Root), `{"configurations":{"Project":{"gates":["quality"]}}}`)
			original, err := b.Gates()
			if err != nil {
				t.Fatal(err)
			}
			before := gateFileContents(t, dirs)
			userConfig, projectConfig := readText(t, userConfigPath(b.Home)), readText(t, projectConfigPath(b.Root))
			assertUnchanged := func() {
				t.Helper()
				if !reflect.DeepEqual(gateFileContents(t, dirs), before) {
					t.Fatal("invalid metadata changed gate file content or directory entries")
				}
				if readText(t, userConfigPath(b.Home)) != userConfig || readText(t, projectConfigPath(b.Root)) != projectConfig {
					t.Fatal("invalid gate changed configuration selections")
				}
				current, err := b.Gates()
				if err != nil || !reflect.DeepEqual(current, original) {
					t.Fatal("invalid metadata changed readable catalog", err)
				}
			}
			for repeat := 0; repeat < 2; repeat++ {
				if _, err := b.CreateGate("new-gate", []string{"user", "project"}, content); err == nil {
					t.Fatal("created gate with invalid metadata")
				}
				assertUnchanged()
				gate := mustGate(t, b, "quality")
				if err := b.SaveGate(gate.ID, gate.Layer, gate.Path, content, gate.Revision); err == nil {
					t.Fatal("saved gate with invalid metadata")
				}
				assertUnchanged()
			}
			valid := " \r\n ---\r\ndescription: valid revised description\r\n---\r\n# Gate\r\n\r\nValid body.\r\n"
			gate := mustGate(t, b, "quality")
			if err := b.SaveGate(gate.ID, gate.Layer, gate.Path, valid, gate.Revision); err != nil {
				t.Fatal("valid correction cannot be saved", err)
			}
			saved := mustGate(t, b, "quality")
			if saved.Content != valid || saved.Description != "valid revised description" || readText(t, saved.Path) != valid {
				t.Fatal("valid content or normalized metadata changed", saved)
			}
			if _, err := b.CreateGate("new-gate", []string{"user", "project"}, valid); err != nil {
				t.Fatal("valid multilayer create rejected", err)
			}
			for _, layer := range []string{"user", "project"} {
				if readText(t, filepath.Join(dirs[layer], "new-gate.md")) != valid {
					t.Fatal("valid multilayer content changed", layer)
				}
			}
		})
	}
}

func gateFileContents(t *testing.T, dirs map[string]string) map[string]string {
	t.Helper()
	contents := map[string]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				contents[path] = readText(t, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return contents
}
