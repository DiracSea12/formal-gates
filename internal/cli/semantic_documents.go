package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"formal-gates/internal/installation"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

func runRequirement(args []string, streams IO) (int, error) {
	command := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("requirement "+command, flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	root := fs.String("root", ".", "project root")
	vcsName := fs.String("vcs", "", "git, svn or p4; omitted uses the working copy rooted at the project")
	runPosition := fs.Int("run", 0, "select current formal run by published position")
	runID := fs.String("run-id", "", "program integration: exact run id")
	path := fs.String("file", "", "new requirement document filename")
	documentPosition := fs.Int("document", 0, "published existing document position")
	item := fs.Int("item", 0, "published requirement position; 0 appends a new item")
	condition := fs.Int("condition", 0, "published acceptance position; 0 appends a new condition")
	title := fs.String("title", "", "new title prose")
	body := fs.String("requirement", "", "new requirement prose")
	acceptance := fs.String("acceptance", "", "new acceptance condition prose")
	source := fs.String("source", "", "new source prose")
	context := fs.String("context", "", "new background prose; omitted retains the original")
	solution := fs.String("solution", "", "new solution prose; omitted retains the original")
	removeCondition := fs.Bool("remove-condition", false, "remove the selected acceptance condition")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	fullRoot, err := filepath.Abs(*root)
	if err != nil {
		return 1, err
	}
	if *path != "" && command != "append" {
		return 1, fmt.Errorf("--file is only for initial append; select an existing document by its published position")
	}
	if *path != "" && *documentPosition != 0 {
		return 1, fmt.Errorf("choose a new file or an existing document position")
	}
	var requirementSource string
	if *path == "" && *documentPosition == 0 {
		f, selected, err := streams.selectWorkflowRun(fullRoot, runID, *runPosition, streams.Stdout)
		if err != nil {
			return 1, err
		}
		if !selected {
			return 0, nil
		}
		if f != nil {
			run, err := f.Show()
			if err != nil {
				return 1, err
			}
			if run.IntakeConfirmationReceipt != nil {
				requirementSource = run.IntakeConfirmationReceipt.RequirementSource
			}
		}
	}
	if *path == "" && requirementSource == "" {
		published, err := loadPublishedIntakeMaterials(fullRoot)
		if err != nil {
			return 1, err
		}
		selected, documents, err := selectRequirementDocument(fullRoot, *vcsName, published, *documentPosition)
		if err != nil {
			return 1, err
		}
		if selected == "" {
			if command == "show" {
				return printText(streams.Stdout, requirementDocumentsText(documents))
			}
			return 1, fmt.Errorf("select the requirement document with --document, or use --file for a new one\n%s", requirementDocumentsText(documents))
		}
		requirementSource = selected
	}
	target := requirementSource
	if *path != "" {
		target = *path
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(fullRoot, target)
	}
	relative, err := filepath.Rel(fullRoot, target)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return 1, fmt.Errorf("requirement document must be within the project")
	}
	if command == "show" {
		return printRequirement(streams.Stdout, fullRoot, relative)
	}
	if command != "edit" && command != "append" && command != "remove" {
		return 1, fmt.Errorf("requirement command must be show, append, edit or remove")
	}
	if err := app.FrozenMaterialWrite(fullRoot, target); err != nil {
		return 1, err
	}
	data, err := os.ReadFile(target)
	if *path != "" && !os.IsNotExist(err) {
		return 1, fmt.Errorf("--file creates a new document; select the existing document by its published position")
	}
	if err != nil && !(command == "append" && os.IsNotExist(err)) {
		return 1, err
	}
	if command == "append" && *item != 0 {
		return 1, fmt.Errorf("append does not select an existing requirement")
	}
	change := requirement.SemanticChange{Item: *item, Condition: *condition, Remove: command == "remove", RemoveCondition: *removeCondition}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "title":
			change.Title = title
		case "requirement":
			change.Requirement = body
		case "acceptance":
			change.Acceptance = acceptance
		case "source":
			change.Source = source
		case "context":
			change.Context = context
		case "solution":
			change.Solution = solution
		}
	})

	if command == "remove" && *item == 0 {
		return 1, fmt.Errorf("remove requires --item")
	}
	if command == "edit" && *item == 0 && change.Context == nil && change.Solution == nil {
		return 1, fmt.Errorf("edit requires --item or new --context/--solution prose")
	}
	if len(data) == 0 && change.Solution == nil {
		return 1, fmt.Errorf("initial requirement creation requires --solution prose")
	}
	rendered, err := requirement.RenderSemanticChange(relative, data, change)
	if err != nil {
		return 1, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return 1, err
	}
	if err := os.WriteFile(target, rendered, 0644); err != nil {
		return 1, err
	}
	return printRequirement(streams.Stdout, fullRoot, relative)
}

// printRequirement shows how the program reads a requirement document.
func printRequirement(out io.Writer, root, path string) (int, error) {
	preview, err := app.PrepareIntake(root, path, "", nil, true)
	if err != nil {
		return 1, err
	}
	return printText(out, strings.TrimSpace("需求："+path+"\n\n"+requirementPointsText(preview.RequirementDocument)))
}

// requirementPointsText numbers the requirements as requirement edit selects
// them. An ordinary document has none.
func requirementPointsText(document *requirement.FrozenRequirementProjection) string {
	if document == nil {
		return ""
	}
	var points []string
	for index, item := range document.Requirements {
		var conditions []string
		for _, condition := range item.AcceptanceConditions {
			conditions = append(conditions, condition.ID)
		}
		points = append(points, fmt.Sprintf("%d. %s %s（%s）", index+1, item.ID, item.Title, strings.Join(conditions, "、")))
	}
	return workflowNumberedText("需求和验收条件", points)
}

type requirementDocumentChoice struct {
	Position int    `json:"position"`
	Path     string `json:"path"`
}

// selectRequirementDocument resolves a position in the published list. Without a
// position or a list it uses the project's only requirement document, and
// returns the documents to choose from when there is not exactly one.
func selectRequirementDocument(root, providerName string, published []requirementDocumentChoice, position int) (string, []requirementDocumentChoice, error) {
	if position == 0 || published == nil {
		materials, documents, err := intakeMaterials(root, providerName)
		if err != nil {
			return "", nil, err
		}
		if len(documents) == 0 {
			return "", nil, nil
		}
		if err := publishIntakeMaterials(root, materials); err != nil {
			return "", nil, err
		}
		if len(documents) > 1 {
			return "", documents, nil
		}
		if position == 0 {
			return documents[0].Path, nil, nil
		}
		published = materials
	}
	path, err := selectPublishedMaterial(root, published, position)
	return path, nil, err
}

func requirementDocumentsText(documents []requirementDocumentChoice) string {
	if len(documents) == 0 {
		return "项目里没有需求文档。先用 requirement append 写好；要选用其他文件，用 --precheck --materials 列出全部材料。"
	}
	return intakeMaterialsText(documents)
}

// publishedIntakeMaterialsFile holds the one project material list the program last published;
// positions in --document, --solution-document and --artifact-document select from it.
func publishedIntakeMaterialsFile(root string) string {
	return filepath.Join(root, ".gates", "tmp", "intake-materials", "published.json")
}

func publishIntakeMaterials(root string, materials []requirementDocumentChoice) error {
	body, err := json.MarshalIndent(materials, "", "  ")
	if err != nil {
		return err
	}
	path := publishedIntakeMaterialsFile(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return app.WriteOriginalPayload(path, append(body, byte(10)), false)
}

func printIntakeMaterials(root, providerName string, out io.Writer) (int, error) {
	materials, _, err := intakeMaterials(root, providerName)
	if err != nil {
		return 1, err
	}
	if err := publishIntakeMaterials(root, materials); err != nil {
		return 1, err
	}
	return printText(out, intakeMaterialsText(materials))
}

// intakeMaterialsText lists published materials. A long list ends where a tool
// result is full.
func intakeMaterialsText(materials []requirementDocumentChoice) string {
	if len(materials) == 0 {
		return "项目里没有可以选择的材料。先写好需求文件。"
	}
	var lines []string
	for _, material := range materials {
		lines = append(lines, fmt.Sprintf("%d. %s", material.Position, material.Path))
	}
	const title = "项目材料，用序号选择（document）"
	shown := harness.FitResult(len(title), lines)
	text := workflowNumberedText(title, lines[:shown])
	if shown < len(lines) {
		text += fmt.Sprintf("\n另有 %d 个文件没有列出。", len(lines)-shown)
	}
	return text
}

// selectPublishedMaterial resolves a position against the published list, never a fresh enumeration.
func selectPublishedMaterial(root string, published []requirementDocumentChoice, position int) (string, error) {
	index := slices.IndexFunc(published, func(choice requirementDocumentChoice) bool {
		return choice.Position == position
	})
	if index < 0 {
		return "", fmt.Errorf("position %d is not in the published material list; list project materials with --precheck --materials", position)
	}
	path := published[index].Path
	if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("published material %s no longer exists; list project materials again with --precheck --materials", path)
	}
	return path, nil
}

// loadPublishedIntakeMaterials returns nil when no list has been published.
func loadPublishedIntakeMaterials(root string) ([]requirementDocumentChoice, error) {
	body, err := os.ReadFile(publishedIntakeMaterialsFile(root))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var published []requirementDocumentChoice
	if err := json.Unmarshal(body, &published); err != nil {
		return nil, fmt.Errorf("published material list is unreadable; list project materials again with --precheck --materials: %w", err)
	}
	return published, nil
}

func selectIntakeDocuments(root, providerName string, requirementPath *string, document int, solutionPath *string, solution int, artifacts *stringListFlag, artifactPositions []int, out io.Writer) (bool, error) {
	if document != 0 && *requirementPath != "" {
		return false, fmt.Errorf("select a document position or exact requirement file")
	}
	if solution != 0 && *solutionPath != "" || len(artifactPositions) != 0 && len(*artifacts) != 0 {
		return false, fmt.Errorf("select confirmation material positions or exact material files")
	}
	// Every position counts in the list the caller saw, before selecting the
	// only requirement document publishes a new one.
	published, err := loadPublishedIntakeMaterials(root)
	if err != nil {
		return false, err
	}
	if *requirementPath == "" {
		selected, documents, err := selectRequirementDocument(root, providerName, published, document)
		if err != nil {
			return false, err
		}
		if selected == "" {
			_, err := printText(out, requirementDocumentsText(documents))
			return false, err
		}
		*requirementPath = selected
	}
	if solution != 0 {
		path, err := selectPublishedMaterial(root, published, solution)
		if err != nil {
			return false, err
		}
		*solutionPath = path
	}
	for _, position := range artifactPositions {
		path, err := selectPublishedMaterial(root, published, position)
		if err != nil {
			return false, err
		}
		*artifacts = append(*artifacts, path)
	}
	return true, nil
}

// commitIntakeMaterials commits the explicitly selected materials that differ
// from the snapshot. Other pending changes stay outside the commit.
func commitIntakeMaterials(provider *vcs.Provider, candidate app.IntakeConfirmationReceipt) error {
	var paths []string
	for _, artifact := range candidate.Artifacts {
		if !artifact.Referenced {
			paths = append(paths, artifact.Path)
		}
	}
	selected := provider.WithRecords()
	if err := selected.Track(paths); err != nil {
		return err
	}
	return selected.CommitPaths("记录需求文档 "+candidate.RequirementSource, "HEAD", paths)
}

// intakeMaterials numbers the project files outside runtime metadata, including
// uncommitted drafts; precheck commits the materials it selects. Requirement
// documents, also returned alone, come first, then other Markdown files.
func intakeMaterials(root, providerName string) (materials, documents []requirementDocumentChoice, err error) {
	files, err := installation.ProjectRuntimeFiles(root)
	if err != nil {
		return nil, nil, workflowInstallationError{err}
	}
	if providerName == "" {
		if providerName, err = vcs.Detect(root, nil); err != nil {
			return nil, nil, err
		}
	}
	files = lifecycle.VCSRuntimeFiles(files)
	var paths []string
	if providerName != "" {
		provider := vcs.NewNative(root, providerName, nil).WithRuntimeFiles(files)
		if err := provider.VerifyRoot(); err != nil {
			return nil, nil, err
		}
		paths, err = provider.VisiblePaths(true)
	} else {
		err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if entry.Name() == ".git" || entry.Name() == ".svn" || settings.RuntimePath(relative) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.IsDir() && entry.Type().IsRegular() {
				paths = append(paths, filepath.ToSlash(relative))
			}
			return nil
		})
	}
	if err != nil {
		return nil, nil, err
	}
	var requirements, notes, others []string
	for _, path := range paths {
		path = filepath.ToSlash(path)
		file := filepath.Join(root, path)
		entry, err := os.Lstat(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !entry.Mode().IsRegular() {
			continue
		}
		if files.ContainsFile(file) || settings.RuntimePath(path) || slices.Contains(strings.Split(path, "/"), ".svn") {
			continue
		}
		if !strings.EqualFold(filepath.Ext(path), ".md") {
			others = append(others, path)
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, nil, err
		}
		// A document counts as soon as it has a requirement; the precheck
		// reports what it still lacks.
		if document, _ := requirement.ParseRequirementProjection(path, data); len(document.Requirements) != 0 {
			requirements = append(requirements, path)
		} else {
			notes = append(notes, path)
		}
	}
	for _, path := range slices.Concat(requirements, notes, others) {
		materials = append(materials, requirementDocumentChoice{Position: len(materials) + 1, Path: path})
	}
	return materials, materials[:len(requirements)], nil
}
