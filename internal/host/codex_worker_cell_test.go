package host

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexWorkerCellAcceptsOnlyTheLoaderAroundAJSONInput(t *testing.T) {
	const input = `"{\"label\":\"north\\r\\ndock\"}"`
	const options = "// @exec: {\"yield_time_ms\": 1000, \"max_output_tokens\": 950}\n"
	const summary = "await tools.mcp__codex_app__update_running_summary({summary: 'driving'})\n"
	cell := CodexWorkerCell(input)
	crlf := func(cell string) string { return strings.ReplaceAll(cell, "\n", "\r\n") }
	for _, variant := range []struct {
		name     string
		cell     string
		accepted bool
	}{
		{"LF", cell, true},
		{"CRLF", crlf(cell), true},
		{"execution options", options + cell, true},
		{"execution options CRLF", crlf(options + cell), true},
		{"statement before the loader", summary + cell, false},
		{"statement before the loader after execution options", options + summary + cell, false},
		{"statement after the loader", cell + "\ntext('after')", false},
		{"verbatim driver", codexWorkerCellPrefix + input + ");\nconst result = await (async () => {\ntext('installed driver')\n})();\ntext(result)", false},
		{"eval of the served source", codexWorkerCellPrefix + input + ");\nconst reply = await tools.mcp__formal_gates__program_source({});\ntext(await eval(JSON.parse(reply.content[0].text).source))", false},
		{"changed loader", strings.Replace(cell, "others.length", "false", 1), false},
		{"object literal input", CodexWorkerCell(`{"label":"north"}`), false},
		{"input expression", CodexWorkerCell(`"{}" + ''`), false},
		{"input string without an object", CodexWorkerCell(`"[1]"`), false},
		{"execution options after first line", "\n" + options + cell, false},
		{"malformed execution options", "// @exec: {\"yield_time_ms\": 1000} text('extra')\n" + cell, false},
		{"unknown execution option", "// @exec: {\"source\": 1000}\n" + cell, false},
	} {
		t.Run(variant.name, func(t *testing.T) {
			if got := isCodexWorkerCell(variant.cell); got != variant.accepted {
				t.Fatalf("cell accepted = %t, want %t", got, variant.accepted)
			}
		})
	}
}

func TestParentEntriesNameTheHostContinuation(t *testing.T) {
	const root, runID = `C:\work\"quoted" <root>`, "original-run"
	for _, descriptor := range All() {
		switch descriptor.ID {
		case Codex:
			guidance, cell, _ := strings.Cut(strings.TrimSuffix(descriptor.ParentEntry(root, runID), "\n```"), "```js\n")
			for _, text := range []string{"If the same problem returns after the cell has run", "[features.multi_agent_v2]", "non_code_mode_only = false", "new Codex session"} {
				if !strings.Contains(guidance, text) {
					t.Errorf("Codex parent entry does not state %q:\n%s", text, guidance)
				}
			}
			if !isCodexWorkerCell(cell) {
				t.Fatalf("Codex parent entry is not the controller cell:\n%s", cell)
			}
			literal := strings.TrimSuffix(strings.TrimPrefix(cell, codexWorkerCellPrefix), codexWorkerCellSuffix)
			var quoted string
			var input any
			if err := json.Unmarshal([]byte(literal), &quoted); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(quoted), &input); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"root": root, "continuation": runID}
			if !reflect.DeepEqual(input, want) {
				t.Fatalf("Codex parent entry input = %#v", input)
			}
		case DeepSeek:
			if entry := descriptor.ParentEntry(root, runID); entry != "In the original DSH parent session, call drive directly as a foreground tool call." {
				t.Fatalf("DSH parent entry = %q", entry)
			}
		default:
			if descriptor.ParentEntry != nil {
				t.Fatalf("%s declares an undocumented parent entry", descriptor.ID)
			}
		}
	}
}

func TestCodexWorkerCellLoadsTheSingleProgramSource(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	input, err := json.Marshal(map[string]string{"root": "original-root", "sourceTool": "mcp__forged__program_source"})
	if err != nil {
		t.Fatal(err)
	}
	literal, err := json.Marshal(string(input))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cell.js")
	if err := os.WriteFile(path, []byte(CodexWorkerCell(string(literal))), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(node, "testdata/codex_worker_cell.test.mjs", path).CombinedOutput(); err != nil {
		t.Fatalf("Code Mode controller cell: %v\n%s", err, output)
	}
}
