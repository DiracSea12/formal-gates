package installation

import (
	"fmt"
	yaml "gopkg.in/yaml.v3"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func validateCI(root string, result *Result) {
	path := filepath.Join(root, ".github", "workflows", "portable-validation.yml")
	text, err := readText(path)
	if err != nil {
		result.add(".github/workflows/portable-validation.yml", fmt.Sprintf("cannot read CI workflow: %v", err))
		return
	}
	validateCIText(text, result)
	workflow, err := parseCIWorkflow(text)
	if err != nil {
		result.add(".github/workflows/portable-validation.yml", fmt.Sprintf("cannot parse CI workflow permissions: %v", err))
		return
	}
	validateCIStructure(workflow, result)
}

// completeTestRun lists the parts of the CI workflow that together execute every
// test of every package afresh. Their time and parallelism budgets belong to the
// CI machines.
var completeTestRun = []*regexp.Regexp{
	regexp.MustCompile(`go test -json -count=1 .*"-tags=qastructure,e2e" .*\$\(go list \./cmd/\.\.\. \./internal/\.\.\. \| grep -v '/internal/app\$'\)`),
	regexp.MustCompile(`go test "-tags=qastructure,e2e" -list \. \./internal/app`),
	regexp.MustCompile(`go test -json -count=1 .*"-tags=qastructure,e2e" .*-run "\^\(\$tests\)\$" \./internal/app`),
	regexp.MustCompile(`check: \[tests, application 1/4, application 2/4, application 3/4, application 4/4, `),
}

func validateCIText(text string, result *Result) {
	for _, part := range completeTestRun {
		if !part.MatchString(text) {
			result.add(".github/workflows/portable-validation.yml", "CI must run the complete Go test suite: "+part.String())
		}
	}
	for _, required := range []string{
		"windows-latest",
		"macos-arm64",
		"macos-amd64",
		"ubuntu-latest",
		"go vet ./cmd/... ./internal/...",
		"go build -o",
		"git archive --format=",
		"FORMAL_GATES_ARCHIVE_ROOT",
		"package validate --root",
		"canary portable --root",
		"portable-canary.json",
		"portable-canary-windows-amd64.json",
		"portable-canary-macos-arm64.json",
		"portable-canary-macos-amd64.json",
		"portable-canary-linux-amd64.json",
		"SHA256SUMS-windows-amd64.txt",
		"SHA256SUMS-macos-arm64.txt",
		"SHA256SUMS-macos-amd64.txt",
		"SHA256SUMS-linux-amd64.txt",
		"actions/upload-artifact",
		"actions/download-artifact",
		"gh release upload",
	} {
		if !strings.Contains(text, required) {
			result.add(".github/workflows/portable-validation.yml", "missing required CI validation text: "+required)
		}
	}
	for _, required := range []string{
		"suffix: macos-arm64",
		"suffix: macos-amd64",
		"binary: formal-gates-macos-arm64",
		"binary: formal-gates-macos-amd64",
	} {
		if !strings.Contains(text, required) {
			result.add(".github/workflows/portable-validation.yml", "missing required macOS matrix text: "+required)
		}
	}
	if strings.Contains(text, "go run ./cmd/formal-gates package validate --root .") {
		result.add(".github/workflows/portable-validation.yml", "package validation must run the built native binary, not go run")
	}
	if !strings.Contains(text, "bin") || !strings.Contains(text, "formal-gates.exe") || !strings.Contains(text, "formal-gates") {
		result.add(".github/workflows/portable-validation.yml", "CI must validate with bin/formal-gates(.exe)")
	}
}

func validateCIStructure(workflow ciWorkflow, result *Result) {
	if !workflow.Events["release"] {
		result.add(".github/workflows/portable-validation.yml", "workflow must run on GitHub Release events")
	}
	if !hasExactContentsPermission(workflow.Permissions, "read") {
		result.add(".github/workflows/portable-validation.yml", "workflow-level contents permission must be read-only")
	}
	for name, job := range workflow.Jobs {
		if name != "release-evidence" && grantsContentsWrite(job.Permissions) {
			result.add(".github/workflows/portable-validation.yml", "only the release evidence job may request contents: write")
		}
	}
	releaseJob, ok := workflow.Jobs["release-evidence"]
	if !ok {
		result.add(".github/workflows/portable-validation.yml", "release evidence job is missing")
		return
	}
	if !hasExactContentsPermission(releaseJob.Permissions, "write") {
		result.add(".github/workflows/portable-validation.yml", "release evidence job must carry its own contents: write permission")
	}
	if !slices.Contains(releaseJob.Needs, "go-validation") {
		result.add(".github/workflows/portable-validation.yml", "release evidence job must depend on go-validation")
	}
	if !isReleaseEventCondition(releaseJob.Condition) {
		result.add(".github/workflows/portable-validation.yml", "release evidence job must be limited to the release event")
	}
}

func validateBootstrapScripts(root string, result *Result) {
	bashPath := filepath.Join(root, "install.command")
	powershellPath := filepath.Join(root, "install.ps1")
	batchPath := filepath.Join(root, "install.bat")
	if !isFile(bashPath) && !isFile(powershellPath) && !isFile(batchPath) {
		return
	}

	if !isFile(batchPath) {
		result.add("install.bat", "bootstrap script set is incomplete")
	} else {
		batch, err := readText(batchPath)
		if err != nil {
			result.add("install.bat", fmt.Sprintf("cannot read bootstrap script: %v", err))
		} else {
			for _, required := range []string{
				"powershell",
				"-File",
				`%~dp0install.ps1`,
				"exit /b %ERRORLEVEL%",
			} {
				if !strings.Contains(batch, required) {
					result.add("install.bat", "bootstrap script is not bound to PowerShell bootstrap entrypoint: "+required)
				}
			}
		}
	}

	bash, err := readText(bashPath)
	if err != nil {
		result.add("install.command", fmt.Sprintf("cannot read bootstrap script: %v", err))
	} else {
		for _, required := range []string{
			`Darwin) os="macos" ;;`,
			"macos-arm64|macos-amd64|linux-amd64",
			`binary="formal-gates-${suffix}"`,
			`canary="portable-canary-${suffix}.json"`,
			`checksums="SHA256SUMS-${suffix}.txt"`,
			`"$candidate" install --print-launcher "${target_args[@]}"`,
			`--release-root "$install_root"`,
			`--binary-target "$binary_target"`,
		} {
			if !strings.Contains(bash, required) {
				result.add("install.command", "bootstrap script is not bound to release asset contract: "+required)
			}
		}
		for _, forbidden := range []string{`os="darwin"`, "linux-arm64", "windows-arm64"} {
			if strings.Contains(bash, forbidden) {
				result.add("install.command", "bootstrap script references unpublished release suffix: "+forbidden)
			}
		}
		for _, forbidden := range []string{"ln -s", "ln -sf", "rm -rf \"$install_root\"", "rm -rf \"$release"} {
			if strings.Contains(bash, forbidden) {
				result.add("install.command", "bootstrap script must not mutate a live release pointer directly: "+forbidden)
			}
		}
	}

	powershell, err := readText(powershellPath)
	if err != nil {
		result.add("install.ps1", fmt.Sprintf("cannot read bootstrap script: %v", err))
	} else {
		for _, required := range []string{
			`$suffix -ne "windows-amd64"`,
			`$asset = "formal-gates-$suffix.exe"`,
			`$canary = "portable-canary-$suffix.json"`,
			`$checksums = "SHA256SUMS-$suffix.txt"`,
			`foreach ($file in @($asset, $canary))`,
			`throw "checksum validation failed: $file"`,
			`$candidate install --print-launcher @targetArgs`,
			`"--release-root", $installRoot`,
			`"--binary-target", $formalBinary`,
		} {
			if !strings.Contains(powershell, required) {
				result.add("install.ps1", "bootstrap script is not bound to release asset contract: "+required)
			}
		}
		for _, forbidden := range []string{"windows-arm64", "linux-arm64", "darwin"} {
			if strings.Contains(strings.ToLower(powershell), forbidden) {
				result.add("install.ps1", "bootstrap script references unpublished release suffix: "+forbidden)
			}
		}
		for _, forbidden := range []string{"SymbolicLink", "Remove-Item $installRoot", "Remove-Item $current"} {
			if strings.Contains(powershell, forbidden) {
				result.add("install.ps1", "bootstrap script must not mutate a live release pointer directly: "+forbidden)
			}
		}
	}
}

type ciWorkflow struct {
	Permissions map[string]string
	Jobs        map[string]ciJob
	Events      map[string]bool
}

type ciJob struct {
	Permissions map[string]string
	Needs       []string
	Condition   string
}

func parseCIWorkflow(text string) (ciWorkflow, error) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(text), &root); err != nil {
		return ciWorkflow{}, err
	}
	if len(root.Content) == 0 {
		return ciWorkflow{}, fmt.Errorf("empty workflow")
	}
	doc := root.Content[0]
	workflow := ciWorkflow{Jobs: map[string]ciJob{}, Events: map[string]bool{}}
	if node := yamlMappingValue(doc, "on"); node != nil {
		workflow.Events = parseEventsNode(node)
	}
	if node := yamlMappingValue(doc, "permissions"); node != nil {
		workflow.Permissions = parsePermissionsNode(node)
	}
	jobs := yamlMappingValue(doc, "jobs")
	if jobs == nil {
		return workflow, nil
	}
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		name := jobs.Content[i].Value
		jobNode := jobs.Content[i+1]
		if jobNode.Kind != yaml.MappingNode {
			continue
		}
		workflow.Jobs[name] = parseJobNode(jobNode)
	}
	return workflow, nil
}

func parseEventsNode(node *yaml.Node) map[string]bool {
	events := map[string]bool{}
	switch node.Kind {
	case yaml.ScalarNode:
		events[node.Value] = true
	case yaml.SequenceNode:
		for _, item := range node.Content {
			events[item.Value] = true
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			events[node.Content[i].Value] = true
		}
	}
	return events
}

func parseJobNode(node *yaml.Node) ciJob {
	job := ciJob{}
	if permissions := yamlMappingValue(node, "permissions"); permissions != nil {
		job.Permissions = parsePermissionsNode(permissions)
	}
	if needs := yamlMappingValue(node, "needs"); needs != nil {
		job.Needs = parseNeedsNode(needs)
	}
	if condition := yamlMappingValue(node, "if"); condition != nil {
		job.Condition = strings.TrimSpace(condition.Value)
	}
	return job
}

func yamlMappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func parsePermissionsNode(node *yaml.Node) map[string]string {
	permissions := map[string]string{}
	switch node.Kind {
	case yaml.ScalarNode:
		permissions["*"] = strings.ToLower(node.Value)
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := strings.ToLower(node.Content[i].Value)
			value := strings.ToLower(node.Content[i+1].Value)
			permissions[key] = value
		}
	}
	return permissions
}

func parseNeedsNode(node *yaml.Node) []string {
	switch node.Kind {
	case yaml.ScalarNode:
		return []string{node.Value}
	case yaml.SequenceNode:
		needs := make([]string, 0, len(node.Content))
		for _, item := range node.Content {
			needs = append(needs, item.Value)
		}
		return needs
	}
	return nil
}

func hasExactContentsPermission(permissions map[string]string, expected string) bool {
	return len(permissions) == 1 && permissions["contents"] == expected
}

func grantsContentsWrite(permissions map[string]string) bool {
	return permissions["contents"] == "write" || permissions["*"] == "write-all"
}

func isReleaseEventCondition(condition string) bool {
	normalized := strings.ReplaceAll(condition, " ", "")
	return normalized == "github.event_name=='release'" || normalized == "${{github.event_name=='release'}}"
}
