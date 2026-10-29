package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/requirement"
	"formal-gates/internal/validate"
)

func runRequirement(args []string, streams IO) (int, error) {
	command := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("requirement "+command, flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	root := fs.String("root", ".", "project root")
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
	if *path == "" {
		f, selected, err := selectWorkflowRun(fullRoot, runID, *runPosition, streams.Stdout)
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
	if *documentPosition != 0 || *path == "" && requirementSource == "" {
		if *documentPosition == 0 {
			if command != "show" {
				return 1, fmt.Errorf("select a published --document position, or use --file for a new document")
			}
			materials, err := publishIntakeMaterials(fullRoot)
			if err != nil {
				return 1, err
			}
			documents, err := requirementDocuments(fullRoot, materials)
			if err != nil {
				return 1, err
			}
			return printJSON(streams.Stdout, documents)
		}
		published, err := loadPublishedIntakeMaterials(fullRoot)
		if err != nil {
			return 1, err
		}
		requirementSource, err = selectPublishedMaterial(fullRoot, published, *documentPosition)
		if err != nil {
			return 1, err
		}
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
		preview, err := facade.PrepareIntake(fullRoot, relative, "", nil, true)
		if err != nil {
			return 1, err
		}
		return printJSON(streams.Stdout, preview)
	}
	if command != "edit" && command != "append" && command != "remove" {
		return 1, fmt.Errorf("requirement command must be show, append, edit or remove")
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
	preview, err := facade.PrepareIntake(fullRoot, relative, "", nil, true)
	if err != nil {
		return 1, err
	}
	return printJSON(streams.Stdout, preview)
}

type requirementDocumentChoice struct {
	Position int    `json:"position"`
	Path     string `json:"path"`
}

func repositoryMetadata(entry os.DirEntry) bool {
	return entry.Name() == ".git" || entry.IsDir() && entry.Name() == ".svn"
}

func requirementDocuments(root string, materials []requirementDocumentChoice) ([]requirementDocumentChoice, error) {
	documents := []requirementDocumentChoice{}
	for _, material := range materials {
		if !strings.EqualFold(filepath.Ext(material.Path), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, material.Path))
		if err != nil {
			return documents, err
		}
		if _, err := requirement.ParseRequirementProjection(material.Path, data); err == nil {
			documents = append(documents, material)
		}
	}
	return documents, nil
}

// Intake materials are the project's ordinary files, excluding repository and runtime metadata.
func intakeMaterials(root string) ([]requirementDocumentChoice, error) {
	files, err := validate.ProjectRuntimeFiles(root)
	if err != nil {
		return nil, err
	}
	materials := []requirementDocumentChoice{}
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if repositoryMetadata(entry) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if vcs.RuntimePath(relative) {
				return filepath.SkipDir
			}
			return nil
		}
		if files.ContainsFile(path) || !entry.Type().IsRegular() {
			return nil
		}
		materials = append(materials, requirementDocumentChoice{Position: len(materials) + 1, Path: filepath.ToSlash(relative)})
		return nil
	})
	return materials, err
}

// publishedIntakeMaterialsFile holds the one project material list the program last published;
// positions in --document, --solution-document and --artifact-document select from it.
func publishedIntakeMaterialsFile(root string) string {
	return filepath.Join(root, ".gates", "tmp", "intake-materials", "payload-000000001")
}

func publishIntakeMaterials(root string) ([]requirementDocumentChoice, error) {
	materials, err := intakeMaterials(root)
	if err != nil {
		return nil, err
	}
	body, err := json.MarshalIndent(materials, "", "  ")
	if err != nil {
		return nil, err
	}
	path := publishedIntakeMaterialsFile(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if err := facade.WriteOriginalPayload(path, append(body, byte(10)), false); err != nil {
		return nil, err
	}
	return materials, nil
}

func printIntakeMaterials(root string, out io.Writer) (int, error) {
	materials, err := publishIntakeMaterials(root)
	return printValue(out, materials, err)
}

// selectPublishedMaterial resolves a position against the published list, never a fresh enumeration.
func selectPublishedMaterial(root string, published []requirementDocumentChoice, position int) (string, error) {
	index := slices.IndexFunc(published, func(choice requirementDocumentChoice) bool { return choice.Position == position })
	if index < 0 {
		return "", fmt.Errorf("select an original displayed material position")
	}
	path := published[index].Path
	if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("published material %s no longer exists; list project materials again with --precheck --materials", path)
	}
	return path, nil
}

func loadPublishedIntakeMaterials(root string) ([]requirementDocumentChoice, error) {
	body, err := os.ReadFile(publishedIntakeMaterialsFile(root))
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("no published material list; list project materials first with --precheck --materials")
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

func selectIntakeDocuments(root string, requirementPath *string, document int, solutionPath *string, solution int, artifacts *stringListFlag, artifactPositions []int, out io.Writer) (bool, error) {
	if document != 0 && *requirementPath != "" {
		return false, fmt.Errorf("select a document position or exact requirement file")
	}
	if solution != 0 && *solutionPath != "" || len(artifactPositions) != 0 && len(*artifacts) != 0 {
		return false, fmt.Errorf("select confirmation material positions or exact material files")
	}
	var published []requirementDocumentChoice
	positioned := func(position int) (string, error) {
		if published == nil {
			var err error
			if published, err = loadPublishedIntakeMaterials(root); err != nil {
				return "", err
			}
		}
		return selectPublishedMaterial(root, published, position)
	}
	if *requirementPath == "" {
		if document == 0 {
			materials, err := publishIntakeMaterials(root)
			if err != nil {
				return false, err
			}
			if len(materials) != 1 {
				_, err := printJSON(out, materials)
				return false, err
			}
			*requirementPath = materials[0].Path
		} else {
			path, err := positioned(document)
			if err != nil {
				return false, err
			}
			*requirementPath = path
		}
	}
	if solution != 0 {
		path, err := positioned(solution)
		if err != nil {
			return false, err
		}
		*solutionPath = path
	}
	for _, position := range artifactPositions {
		path, err := positioned(position)
		if err != nil {
			return false, err
		}
		*artifacts = append(*artifacts, path)
	}
	return true, nil
}
