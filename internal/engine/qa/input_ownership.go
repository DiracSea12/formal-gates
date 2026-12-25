package qa

import (
	"encoding/json"
	"io"
	"path/filepath"
)

// GoInputOwnership decodes the matched packages from go list -test -json.
// Test inputs are true, production inputs false, and absent keys unknown.
func GoInputOwnership(graph io.Reader, relativeDirectory func(string) (string, error)) (map[string]bool, error) {
	decoder := json.NewDecoder(graph)
	owned := map[string]bool{}
	production := map[string]bool{}
	for {
		var pkg struct {
			Dir, ForTest                                                        string
			Match                                                               []string
			GoFiles, CgoFiles, CFiles, CXXFiles, MFiles, HFiles, FFiles, SFiles []string
			SwigFiles, SwigCXXFiles, SysoFiles, EmbedFiles                      []string
			TestGoFiles, XTestGoFiles, TestEmbedFiles, XTestEmbedFiles          []string
		}
		if err := decoder.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		// Test variants mix production and test fields. Unmatched packages
		// and generated test mains do not describe the workspace's inputs.
		if pkg.ForTest != "" || len(pkg.Match) == 0 {
			continue
		}
		relative, err := relativeDirectory(pkg.Dir)
		if err != nil {
			return nil, err
		}
		add := func(target map[string]bool, lists ...[]string) {
			for _, list := range lists {
				for _, name := range list {
					target[filepath.ToSlash(filepath.Join(relative, name))] = true
				}
			}
		}
		add(owned, pkg.TestGoFiles, pkg.XTestGoFiles, pkg.TestEmbedFiles, pkg.XTestEmbedFiles)
		add(production, pkg.GoFiles, pkg.CgoFiles, pkg.CFiles, pkg.CXXFiles, pkg.MFiles, pkg.HFiles, pkg.FFiles, pkg.SFiles, pkg.SwigFiles, pkg.SwigCXXFiles, pkg.SysoFiles, pkg.EmbedFiles)
	}
	for path := range production {
		owned[path] = false
	}
	return owned, nil
}
