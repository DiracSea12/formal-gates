package vcs

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type svnInfo struct {
	Entries []struct {
		Path       string `xml:"path,attr"`
		Kind       string `xml:"kind,attr"`
		Revision   string `xml:"revision,attr"`
		URL        string `xml:"url"`
		Repository struct {
			Root string `xml:"root"`
			UUID string `xml:"uuid"`
		} `xml:"repository"`
		WC struct {
			Root     string `xml:"wcroot-abspath"`
			Schedule string `xml:"schedule"`
		} `xml:"wc-info"`
		Conflict []struct {
			Type string `xml:"type,attr"`
		} `xml:"conflict"`
	} `xml:"entry"`
}
type svnStatus struct {
	Targets []struct {
		Entries []struct {
			Path   string `xml:"path,attr"`
			Status struct {
				Item         string `xml:"item,attr"`
				Props        string `xml:"props,attr"`
				Switched     bool   `xml:"switched,attr"`
				TreeConflict bool   `xml:"tree-conflicted,attr"`
			} `xml:"wc-status"`
		} `xml:"entry"`
	} `xml:"target"`
}
type svnProperty struct {
	Name     string `xml:"name,attr"`
	Encoding string `xml:"encoding,attr"`
	Value    string `xml:",chardata"`
}

func svnPropertyValues(properties []svnProperty, values map[string][]byte) error {
	for _, property := range properties {
		body := []byte(property.Value)
		if property.Encoding == "base64" {
			var err error
			body, err = base64.StdEncoding.DecodeString(property.Value)
			if err != nil {
				return err
			}
		}
		values[property.Name] = body
	}
	return nil
}

type svnProperties struct {
	Targets []struct {
		Path       string        `xml:"path,attr"`
		Properties []svnProperty `xml:"property"`
	} `xml:"target"`
}
type svnLog struct {
	Entries []struct {
		Revision int    `xml:"revision,attr"`
		Message  string `xml:"msg"`
		Paths    []struct {
			Path    string `xml:",chardata"`
			Action  string `xml:"action,attr"`
			From    string `xml:"copyfrom-path,attr"`
			FromRev int    `xml:"copyfrom-rev,attr"`
		} `xml:"paths>path"`
	} `xml:"logentry"`
}

func (p *Provider) svnXML(target any, args ...string) error {
	body, err := p.runner.RunRaw(p.root, "svn", nil, args...)
	if err != nil {
		return err
	}
	return xml.Unmarshal(body, target)
}
func svnURL(id nativeIdentity) string {
	return id.Scope + "@" + strconv.Itoa(id.Revision)
}

func svnLiteral(path string) string {
	return path + "@"
}
func svnLiterals(paths []string) []string {
	targets := make([]string, len(paths))
	for i, path := range paths {
		targets[i] = svnLiteral(path)
	}
	return targets
}

// Repository paths in XML are decoded; native snapshot identities retain URLs.
func svnURLPath(root, target string) (string, error) {
	base, err := url.Parse(root)
	if err != nil {
		return "", err
	}
	node, err := url.Parse(target)
	if err != nil {
		return "", err
	}
	if base.Scheme != node.Scheme || base.Host != node.Host || base.User.String() != node.User.String() ||
		node.Path != base.Path && !strings.HasPrefix(node.Path, strings.TrimSuffix(base.Path, "/")+"/") {
		return "", fmt.Errorf("SVN URL is outside its bound root")
	}
	return strings.TrimPrefix(node.Path, strings.TrimSuffix(base.Path, "/")), nil
}
func svnRepositoryURL(root, path string) (string, error) {
	node, err := url.Parse(root)
	if err != nil {
		return "", err
	}
	node.Path = strings.TrimSuffix(node.Path, "/") + path
	node.RawPath = ""
	return node.String(), nil
}
func svnEntryKind(value nativeEntry) string {
	// Windows SVN working copies store special nodes as ordinary files.
	if runtime.GOOS != "windows" && value.Properties["svn:special"] != nil {
		return "link"
	}
	return value.Kind
}
func svnWorkingEntry(path string) (nativeEntry, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, syscall.ENOTDIR) {
		err = &os.PathError{Op: "lstat", Path: path, Err: os.ErrNotExist}
	}
	if err != nil {
		return nativeEntry{}, err
	}
	if info.IsDir() {
		return nativeEntry{Kind: "dir"}, nil
	}
	body, err := workingBytes(path)
	if err != nil {
		return nativeEntry{}, err
	}
	value := nativeEntry{Kind: "file", Content: body}
	if info.Mode()&os.ModeSymlink != 0 {
		value.Content = append([]byte("link "), body...)
		value.Properties = map[string][]byte{"svn:special": []byte("*")}
	}
	return value, nil
}

// Replacement scheduling keeps the worker's material until its declared nodes
// are added. A lost delete response resumes from the native delete schedule.
func (p *Provider) svnReplaceKind(key string, want nativeEntry) error {
	var info svnInfo
	if err := p.svnXML(&info, "info", "--xml", "--", svnLiteral(materialPath(p.root, key))); err != nil {
		return err
	}
	if len(info.Entries) != 1 {
		return fmt.Errorf("SVN replacement node is not unique")
	}
	if info.Entries[0].WC.Schedule == "delete" {
		return nil
	}
	old := nativeEntry{Kind: info.Entries[0].Kind}
	var properties svnProperties
	if err := p.svnXML(&properties, "proplist", "--xml", "--verbose", "--", svnLiteral(materialPath(p.root, key))); err != nil {
		return err
	}
	for _, target := range properties.Targets {
		for _, property := range target.Properties {
			if property.Name == "svn:special" {
				old.Properties = map[string][]byte{"svn:special": []byte(property.Value)}
			}
		}
	}
	if svnEntryKind(old) == svnEntryKind(want) {
		return nil
	}
	_, err := p.runner.Run(p.root, "svn", "delete", "--force", "--keep-local", "--", svnLiteral(key))
	return err
}
func (p *Provider) svnResolve(revision string) (string, error) {
	var info svnInfo
	args := []string{"info", "--xml", svnLiteral(p.root)}
	if revision != "" {
		args = []string{"info", "--xml", "-r", revision, svnLiteral(p.root)}
	}
	if err := p.svnXML(&info, args...); err != nil {
		return "", err
	}
	if len(info.Entries) != 1 {
		return "", fmt.Errorf("SVN working copy root is not unique")
	}
	entry := info.Entries[0]
	if revision == "" && !SamePath(entry.WC.Root, p.root) {
		return "", fmt.Errorf("SVN working copy root differs from bound root")
	}
	rev, err := strconv.Atoi(entry.Revision)
	if err != nil {
		return "", err
	}
	if revision != "" {
		rev, err = strconv.Atoi(revision)
		if err != nil {
			return "", err
		}
	}
	return encodeNative(nativeIdentity{Provider: "svn", Repository: entry.Repository.UUID, Scope: entry.URL, Revision: rev, Address: entry.Repository.Root}), nil
}
func (p *Provider) svnStatuses() (svnStatus, error) {
	var status svnStatus
	err := p.svnXML(&status, "status", "--xml", "--no-ignore", svnLiteral(p.root))
	return status, err
}
func (p *Provider) svnPath(native string) string {
	relative, err := filepath.Rel(p.root, native)
	if err == nil && filepath.IsAbs(native) {
		return filepath.ToSlash(relative)
	}
	if native == p.root {
		return "."
	}
	return filepath.ToSlash(native)
}
func (p *Provider) svnChangedPaths() ([]string, error) {
	status, err := p.svnStatuses()
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, target := range status.Targets {
		for _, entry := range target.Entries {
			state := entry.Status
			if state.Item == "ignored" || state.Item == "unversioned" && p.isRuntimeStatusPath(p.svnPath(entry.Path)) {
				continue
			}
			if state.Item != "normal" && state.Item != "none" || state.Props != "normal" && state.Props != "none" && state.Props != "" || state.Switched || state.TreeConflict {
				if state.Item == "unversioned" {
					leaves, err := p.untrackedPaths(p.svnPath(entry.Path))
					if err != nil {
						return nil, err
					}
					paths = append(paths, leaves...)
				} else {
					key := p.svnPath(entry.Path)
					paths = append(paths, key)
					if state.Item == "obstructed" {
						material, err := os.Lstat(materialPath(p.root, key))
						if err != nil {
							return nil, err
						}
						if material.IsDir() {
							leaves, err := p.untrackedPaths(key)
							if err != nil {
								return nil, err
							}
							paths = append(paths, leaves...)
						}
					}
				}
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}
func (p *Provider) svnWorkingRevisions() (map[int]bool, error) {
	var info svnInfo
	if err := p.svnXML(&info, "info", "--xml", "-R", svnLiteral(p.root)); err != nil {
		return nil, err
	}
	revisions := map[int]bool{}
	for _, entry := range info.Entries {
		if entry.WC.Schedule == "add" {
			continue
		}
		revision, err := strconv.Atoi(entry.Revision)
		if err != nil {
			return nil, err
		}
		if revision > 0 {
			revisions[revision] = true
		}
	}
	return revisions, nil
}

// svnEntry reads one immutable repository node, including native properties.
func (p *Provider) svnEntry(id nativeIdentity, path string) (string, error) {
	address, err := svnRepositoryURL(id.Scope, "/"+strings.TrimPrefix(path, "/"))
	if err != nil {
		return "", err
	}
	if path == "." {
		address = id.Scope
	}
	target := address + "@" + strconv.Itoa(id.Revision)
	var info svnInfo
	if err = p.svnXML(&info, "info", "--xml", "-r", strconv.Itoa(id.Revision), target); err != nil {
		if strings.Contains(err.Error(), "W170000") || strings.Contains(err.Error(), "E160013") {
			return "", nil
		}
		return "", err
	}
	if len(info.Entries) != 1 {
		return "", fmt.Errorf("SVN snapshot node is not unique: %s", path)
	}
	value := nativeEntry{Kind: info.Entries[0].Kind, Properties: map[string][]byte{}}
	if value.Kind == "file" {
		value.Content, err = p.runner.RunRaw(p.root, "svn", nil, "cat", target, "-r", strconv.Itoa(id.Revision))
		if err != nil {
			return "", err
		}
	}
	var properties svnProperties
	if err = p.svnXML(&properties, "proplist", "--xml", "--verbose", "-r", strconv.Itoa(id.Revision), target); err != nil {
		return "", err
	}
	for _, node := range properties.Targets {
		if err = svnPropertyValues(node.Properties, value.Properties); err != nil {
			return "", err
		}
	}
	return entryValue(value), nil
}
func (p *Provider) svnEntries(id nativeIdentity) (map[string]string, error) {
	target := svnURL(id)
	var listing struct {
		Lists []struct {
			Entries []struct {
				Name string `xml:"name"`
				Kind string `xml:"kind,attr"`
			} `xml:"entry"`
		} `xml:"list"`
	}
	if err := p.svnXML(&listing, "list", "--xml", "-R", target); err != nil {
		return nil, err
	}
	entries := map[string]nativeEntry{".": {Kind: "dir"}}
	for _, list := range listing.Lists {
		for _, entry := range list.Entries {
			value := nativeEntry{Kind: entry.Kind}
			if entry.Kind == "file" {
				address, err := svnRepositoryURL(id.Scope, "/"+entry.Name)
				if err != nil {
					return nil, err
				}
				body, err := p.runner.RunRaw(p.root, "svn", nil, "cat", address+"@"+strconv.Itoa(id.Revision), "-r", strconv.Itoa(id.Revision))
				if err != nil {
					return nil, err
				}
				value.Content = body
			}
			entries[entry.Name] = value
		}
	}
	var properties svnProperties
	if err := p.svnXML(&properties, "proplist", "--xml", "--verbose", "-R", target); err != nil {
		return nil, err
	}
	for _, target := range properties.Targets {
		key, err := svnURLPath(id.Scope, target.Path)
		if err != nil {
			return nil, err
		}
		key = strings.TrimPrefix(key, "/")
		if key == "" {
			key = "."
		}
		value, ok := entries[key]
		if !ok {
			return nil, fmt.Errorf("SVN property has no snapshot node: %s", key)
		}
		value.Properties = map[string][]byte{}
		if err := svnPropertyValues(target.Properties, value.Properties); err != nil {
			return nil, err
		}
		entries[key] = value
	}
	result := map[string]string{}
	for key, value := range entries {
		result[key] = entryValue(value)
	}
	return result, nil
}
func (p *Provider) svnTrack(paths []string) error {
	status, err := p.svnStatuses()
	if err != nil {
		return err
	}
	for _, target := range status.Targets {
		for _, entry := range target.Entries {
			key := p.svnPath(entry.Path)
			if !slices.Contains(paths, key) {
				continue
			}
			if entry.Status.Item == "modified" || entry.Status.Item == "obstructed" || entry.Status.Item == "deleted" {
				value, err := svnWorkingEntry(materialPath(p.root, key))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return err
				}
				if err = p.svnReplaceKind(key, value); err != nil {
					return err
				}
			}
		}
	}
	status, err = p.svnStatuses()
	if err != nil {
		return err
	}
	for _, target := range status.Targets {
		for _, entry := range target.Entries {
			key := p.svnPath(entry.Path)
			switch entry.Status.Item {
			case "unversioned", "ignored", "deleted":
				for _, declared := range paths {
					if declared != key && !strings.HasPrefix(declared, key+"/") {
						continue
					}
					if _, err := svnWorkingEntry(materialPath(p.root, declared)); os.IsNotExist(err) {
						continue
					} else if err != nil {
						return err
					}
					if _, err = p.runner.Run(p.root, "svn", "add", "--parents", "--force", "--depth", "empty", "--", svnLiteral(declared)); err != nil {
						return err
					}
				}
			case "missing":
				if entry.Status.TreeConflict {
					var info svnInfo
					if err = p.svnXML(&info, "info", "--xml", "--", svnLiteral(materialPath(p.root, key))); err != nil {
						return err
					}
					if len(info.Entries) == 1 && info.Entries[0].Kind == "none" {
						continue
					}
				}
				if slices.Contains(paths, key) {
					if _, err = p.runner.Run(p.root, "svn", "delete", "--force", "--", svnLiteral(key)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
func (p *Provider) svnCommit(message string, paths []string) error {
	// Standard input keeps every character: Subversion reads arguments in the
	// computer's own encoding.
	args := []string{"commit", "--file", "-", "--encoding", "UTF-8", "--depth", "empty", "--"}
	for _, path := range paths {
		args = append(args, svnLiteral(path))
	}
	if _, err := p.runner.RunRaw(p.root, "svn", []byte(message), args...); err != nil {
		return err
	}
	// Commit does not advance unchanged WC nodes. Update to the exact observed
	// operation revision so Resolve and readiness carry one native snapshot.
	id, err := p.svnResolve("")
	if err != nil {
		return err
	}
	bound, _ := decodeNative(id)
	var log svnLog
	if err = p.svnXML(&log, "log", "--xml", "-l", "1", svnLiteral(bound.Scope)); err != nil {
		return err
	}
	if len(log.Entries) != 1 || log.Entries[0].Message != message {
		return fmt.Errorf("SVN commit has no exact operation log")
	}
	bound.Revision = log.Entries[0].Revision
	return p.Synchronize(encodeNative(bound))
}
func (p *Provider) svnMessage(id nativeIdentity) (string, error) {
	var log svnLog
	if err := p.svnXML(&log, "log", "--xml", "-r", strconv.Itoa(id.Revision), svnURL(id)); err != nil {
		return "", err
	}
	if len(log.Entries) != 1 {
		return "", fmt.Errorf("SVN snapshot has no scoped operation")
	}
	return log.Entries[0].Message, nil
}
func (p *Provider) svnAncestor(a, b nativeIdentity) error {
	if a.Revision > b.Revision {
		return fmt.Errorf("SVN source revision is beyond descendant")
	}
	var log svnLog
	if err := p.svnXML(&log, "log", "--xml", "-v", "--stop-on-copy", svnURL(b)); err != nil {
		return err
	}
	relative, err := svnURLPath(b.Address, b.Scope)
	if err != nil {
		return err
	}
	for _, entry := range log.Entries {
		if a.Scope == b.Scope && entry.Revision <= a.Revision {
			return nil
		}
		for _, change := range entry.Paths {
			if change.Path == relative && change.From != "" {
				copy := b
				copy.Scope, err = svnRepositoryURL(b.Address, change.From)
				if err != nil {
					return err
				}
				copy.Revision = change.FromRev
				if err := p.svnAncestor(a, copy); err == nil {
					return nil
				}
			}
		}
	}
	out, err := p.runner.Run(p.root, "svn", "mergeinfo", "--show-revs", "merged", svnURL(a), svnURL(b))
	if err == nil {
		for _, line := range strings.Fields(out) {
			if line == "r"+strconv.Itoa(a.Revision) {
				return nil
			}
		}
	}
	return fmt.Errorf("SVN snapshot has no copy or merge lineage from the required scope")
}
func (p *Provider) svnCount(a, b nativeIdentity) (int, error) {
	if a.Scope != b.Scope {
		return 0, fmt.Errorf("SVN count requires one native scope")
	}
	if a.Revision == b.Revision {
		return 0, nil
	}
	var log svnLog
	if err := p.svnXML(&log, "log", "--xml", "-r", fmt.Sprintf("%d:%d", a.Revision+1, b.Revision), svnURL(b)); err != nil {
		return 0, err
	}
	return len(log.Entries), nil
}
func (p *Provider) svnWorkspaceExists(workspace string, h WorkspaceHandle) (bool, error) {
	if _, err := os.Stat(filepath.Join(workspace, ".svn")); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	native := p.At(workspace, h)
	identity, err := native.Resolve()
	if err != nil {
		return false, err
	}
	id, _ := decodeNative(identity)
	relative, err := svnURLPath(h.URL, id.Scope)
	if err != nil || relative != "" {
		return false, fmt.Errorf("SVN workspace URL differs from its registered scope")
	}
	return true, nil
}
func (p *Provider) svnCreatedRevision(id nativeIdentity, h WorkspaceHandle, message string) (int, error) {
	source, err := svnURLPath(id.Address, id.Scope)
	if err != nil {
		return 0, err
	}
	target, err := svnURLPath(id.Address, h.URL)
	if err != nil {
		return 0, err
	}
	var log svnLog
	if err := p.svnXML(&log, "log", "--xml", "-v", "--stop-on-copy", svnLiteral(h.URL)); err != nil {
		return 0, err
	}
	for _, entry := range log.Entries {
		if entry.Message != message {
			continue
		}
		for _, change := range entry.Paths {
			if change.Path == target && change.From == source && change.FromRev == id.Revision {
				return entry.Revision, nil
			}
		}
	}
	return 0, fmt.Errorf("SVN candidate URL has no exact native copy lineage")
}

// URL absence is an observed native result; other command failures remain I/O.
func (p *Provider) svnURLExists(url string) (bool, error) {
	var info svnInfo
	err := p.svnXML(&info, "info", "--xml", svnLiteral(url))
	if err == nil {
		return len(info.Entries) == 1, nil
	}
	if strings.Contains(err.Error(), "W170000") || strings.Contains(err.Error(), "E160013") {
		return false, nil
	}
	return false, err
}
func (p *Provider) svnCreateWorkspace(workspace string, id nativeIdentity, message string, h WorkspaceHandle) error {
	exists, err := p.svnURLExists(h.URL)
	if err != nil {
		return err
	}
	if !exists {
		if _, err := p.runner.Run(p.root, "svn", "copy", svnURL(id), svnLiteral(h.URL), "-m", message); err != nil {
			return err
		}
	}
	revision, err := p.svnCreatedRevision(id, h, message)
	if err != nil {
		return err
	}
	if exists, err := p.svnWorkspaceExists(workspace, h); err != nil {
		return err
	} else if exists {
		return nil
	}
	// A trailing separator keeps destination names out of SVN's peg parsing.
	_, err = p.runner.Run(p.root, "svn", "checkout", "-r", strconv.Itoa(revision), h.URL+"@"+strconv.Itoa(revision), workspace+"/")
	return err
}
func (p *Provider) svnWorkspaceAbsent(workspace string, h WorkspaceHandle) (bool, error) {
	exists, err := p.svnURLExists(h.URL)
	if err != nil || exists {
		return false, err
	}
	_, err = os.Stat(workspace)
	if os.IsNotExist(err) {
		return true, nil
	}
	return false, err
}
func (p *Provider) svnCleanupWorkspace(workspace, message string, h WorkspaceHandle) error {
	source, err := decodeNative(h.Source)
	if err != nil {
		return err
	}
	exists, err := p.svnURLExists(h.URL)
	if err != nil {
		return err
	}
	if exists {
		var log svnLog
		if err = p.svnXML(&log, "log", "--xml", "-v", "--stop-on-copy", svnLiteral(h.URL)); err != nil {
			return err
		}
		sourcePath, err := svnURLPath(source.Address, source.Scope)
		if err != nil {
			return err
		}
		targetPath, err := svnURLPath(source.Address, h.URL)
		if err != nil {
			return err
		}
		owned := false
		for _, entry := range log.Entries {
			for _, change := range entry.Paths {
				owned = owned || change.Path == targetPath && change.From == sourcePath && change.FromRev == source.Revision
			}
		}
		if !owned {
			return fmt.Errorf("SVN cleanup URL has no registered copy lineage")
		}
		if _, err = p.runner.Run(p.root, "svn", "delete", svnLiteral(h.URL), "-m", message); err != nil {
			return err
		}
	}
	return os.RemoveAll(workspace)
}
func (p *Provider) svnApply(id nativeIdentity, paths []string) error {
	entries, err := p.svnEntries(id)
	if err != nil {
		return err
	}
	paths = slices.Clone(paths)
	slices.SortFunc(paths, func(a, b string) int {
		if (entries[a] == "") != (entries[b] == "") {
			if entries[a] == "" {
				return -1
			}
			return 1
		}
		if entries[a] == "" {
			return strings.Count(b, "/") - strings.Count(a, "/")
		}
		return strings.Count(a, "/") - strings.Count(b, "/")
	})
	for _, key := range paths {
		target := materialPath(p.root, key)
		encoded := entries[key]
		if encoded == "" {
			replacedParent := false
			for parent := filepath.ToSlash(filepath.Dir(key)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
				replacedParent = replacedParent || entries[parent] != "" && entryMode(entries[parent]) != "040000"
			}
			if replacedParent {
				continue
			}
			if _, err := os.Lstat(target); os.IsNotExist(err) {
				continue
			}
			if _, err = p.runner.Run(p.root, "svn", "delete", "--force", "--", svnLiteral(key)); err != nil {
				return err
			}
			continue
		}
		var value nativeEntry
		if err = json.Unmarshal([]byte(encoded), &value); err != nil {
			return err
		}
		actual, inspect := svnWorkingEntry(target)
		if inspect != nil && !os.IsNotExist(inspect) {
			return inspect
		}
		if inspect == nil && svnEntryKind(actual) != svnEntryKind(value) {
			if err = p.svnReplaceKind(key, value); err != nil {
				return err
			}
			if actual.Kind == "dir" {
				removed := slices.Clone(paths)
				slices.SortFunc(removed, func(a, b string) int { return strings.Count(b, "/") - strings.Count(a, "/") })
				for _, path := range removed {
					if strings.HasPrefix(path, key+"/") && entries[path] == "" {
						if err = os.Remove(materialPath(p.root, path)); err != nil && !os.IsNotExist(err) {
							return err
						}
					}
				}
			}
			if err = os.Remove(target); err != nil {
				return err
			}
		}
		if value.Kind == "dir" {
			if err = os.MkdirAll(target, 0755); err != nil {
				return err
			}
		} else {
			if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			if svnEntryKind(value) == "link" {
				actual, inspect := svnWorkingEntry(target)
				if inspect != nil && !os.IsNotExist(inspect) {
					return inspect
				}
				if inspect != nil || svnEntryKind(actual) != "link" || string(actual.Content) != string(value.Content) {
					if err = os.Remove(target); err != nil && !os.IsNotExist(err) {
						return err
					}
					if err = os.Symlink(strings.TrimPrefix(string(value.Content), "link "), target); err != nil {
						return err
					}
				}
			} else if err = os.WriteFile(target, value.Content, 0644); err != nil {
				return err
			}
		}
		if key != "." {
			if _, err = p.runner.Run(p.root, "svn", "add", "--parents", "--force", "--depth", "empty", "--", svnLiteral(key)); err != nil {
				return err
			}
		}
		var properties svnProperties
		if err = p.svnXML(&properties, "proplist", "--xml", "--verbose", svnLiteral(target)); err != nil {
			return err
		}
		for _, node := range properties.Targets {
			for _, property := range node.Properties {
				if _, ok := value.Properties[property.Name]; !ok {
					if _, err = p.runner.Run(p.root, "svn", "propdel", property.Name, "--", svnLiteral(key)); err != nil {
						return err
					}
				}
			}
		}
		for name, body := range value.Properties {
			file, err := os.CreateTemp("", "svn-property-")
			if err != nil {
				return err
			}
			filename := file.Name()
			_, writeErr := file.Write(body)
			closeErr := file.Close()
			if writeErr == nil {
				writeErr = closeErr
			}
			if writeErr == nil {
				_, writeErr = p.runner.Run(p.root, "svn", "propset", name, "-F", filename, "--", svnLiteral(key))
			}
			_ = os.Remove(filename)
			if writeErr != nil {
				return writeErr
			}
		}
	}
	return p.svnTrack(paths)
}
func (p *Provider) svnPending(base, expected string) (Pending, error) {
	paths, err := p.ChangedPaths()
	if err != nil {
		return Pending{}, err
	}
	entries, err := p.IndexEntries()
	if err != nil {
		return Pending{}, err
	}
	result := Pending{Fingerprint: hashValue(entries), Clean: len(paths) == 0, Tracked: len(paths) > 0}
	status, err := p.svnStatuses()
	if err != nil {
		return result, err
	}
	for _, target := range status.Targets {
		for _, entry := range target.Entries {
			if entry.Status.Item == "unversioned" || entry.Status.Item == "missing" {
				if p.excludesTrackedPath(p.svnPath(entry.Path)) || p.recordPath(p.svnPath(entry.Path)) {
					continue
				}
				if entry.Status.Item == "missing" {
					result.Tracked = false
					continue
				}
				leaves, err := p.untrackedPaths(p.svnPath(entry.Path))
				if os.IsNotExist(err) {
					leaves = []string{p.svnPath(entry.Path)}
				} else if err != nil {
					return result, err
				}
				if len(leaves) == 0 {
					continue
				}
				result.Tracked = false
			}
		}
	}
	baseEntries, err := p.TreeEntries(base)
	if err != nil {
		return result, err
	}
	working := map[string]string{}
	for _, entry := range entries {
		working[entry.Path] = entry.Metadata
	}
	for _, change := range p.entryChanges(baseEntries, working) {
		if slices.Contains(paths, change.Path) {
			result.Changes = append(result.Changes, change)
		}
	}

	if expected != "" {
		id, err := decodeNative(expected)
		if err != nil {
			return result, err
		}
		want, err := p.TreeEntries(expected)
		if err != nil {
			return result, err
		}
		changes := p.entryChanges(baseEntries, want)
		remaining, err := p.ChangedPathsFrom(expected)
		if err != nil {
			return result, err
		}
		result.Equal = len(remaining) == 0
		result.Prefix = true
		for _, key := range paths {
			position := slices.IndexFunc(changes, func(c Change) bool { return c.Path == key })
			if position < 0 {
				result.Prefix = false
				continue
			}
			if changes[position].Mode == "000000" {
				_, err := svnWorkingEntry(materialPath(p.root, key))
				result.Prefix = result.Prefix && os.IsNotExist(err)
				continue
			}
			var before, after nativeEntry
			if changes[position].BaseMetadata != "" {
				if err := json.Unmarshal([]byte(changes[position].BaseMetadata), &before); err != nil {
					return result, err
				}
			}
			if err := json.Unmarshal([]byte(changes[position].Metadata), &after); err != nil {
				return result, err
			}
			if changes[position].BaseMetadata != "" && svnEntryKind(before) != svnEntryKind(after) {
				result.Prefix = result.Prefix && (working[key] == want[key] || working[key] == "")
				continue
			}
			old := id.Scope
			if key != "." {
				old, err = svnRepositoryURL(id.Scope, "/"+key)
				if err != nil {
					return result, err
				}
			}
			diff, err := p.runner.RunRaw(p.root, "svn", nil, "diff", "--force", "--depth", "empty", "--old", old+"@"+strconv.Itoa(id.Revision), "--new", svnLiteral(materialPath(p.root, key)))
			if err != nil {
				return result, err
			}
			result.Prefix = result.Prefix && len(diff) == 0
		}

	}
	return result, nil
}
func (p *Provider) svnIndex() ([]IndexEntry, error) {
	var info svnInfo
	if err := p.svnXML(&info, "info", "--xml", "-R", svnLiteral(p.root)); err != nil {
		return nil, err
	}
	values := map[string]nativeEntry{}
	conflicts := map[string]string{}
	for _, node := range info.Entries {
		key := p.svnPath(node.Path)
		value, err := svnWorkingEntry(materialPath(p.root, key))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		values[key] = value
		for _, conflict := range node.Conflict {
			conflicts[key] = conflict.Type
		}
	}
	var properties svnProperties
	if err := p.svnXML(&properties, "proplist", "--xml", "--verbose", "-R", svnLiteral(p.root)); err != nil {
		return nil, err
	}
	for _, node := range properties.Targets {
		key := p.svnPath(node.Path)
		value, ok := values[key]
		if !ok {
			continue
		}
		// Keep actual link metadata; native properties describe its registered node.
		if value.Properties == nil {
			value.Properties = map[string][]byte{}
		}
		if err := svnPropertyValues(node.Properties, value.Properties); err != nil {
			return nil, err
		}
		values[key] = value
	}
	status, err := p.svnStatuses()
	if err != nil {
		return nil, err
	}
	for _, target := range status.Targets {
		for _, node := range target.Entries {
			key := p.svnPath(node.Path)
			if node.Status.Item == "deleted" || node.Status.Item == "missing" {
				for path := range values {
					if path == key || strings.HasPrefix(path, key+"/") {
						delete(values, path)
					}
				}
			}
			if node.Status.Item == "conflicted" || node.Status.Props == "conflicted" || node.Status.TreeConflict {
				conflicts[key] = node.Status.Item + ":" + node.Status.Props
			}
			if node.Status.Item == "obstructed" {
				leaves, err := p.untrackedPaths(key)
				if err != nil {
					return nil, err
				}
				for _, path := range leaves {
					value, err := svnWorkingEntry(materialPath(p.root, path))
					if err != nil {
						return nil, err
					}
					values[path] = value
				}
			}
			if node.Status.Item == "unversioned" && !p.isRuntimeStatusPath(key) {
				body, err := workingBytes(materialPath(p.root, key))
				if err == nil {
					values[key] = nativeEntry{Kind: "file", Content: body}
				}
			}
		}
	}
	var entries []IndexEntry
	for key, conflict := range conflicts {
		if _, exists := values[key]; !exists {
			entries = append(entries, IndexEntry{Path: key, Mode: "000000", Stage: 1, Conflict: conflict})
		}
	}
	for key, value := range values {
		encoded := entryValue(value)
		stage := 0
		if conflicts[key] != "" {
			stage = 1
		}
		entries = append(entries, IndexEntry{Path: key, Mode: entryMode(encoded), Object: entryObject(encoded), Metadata: encoded, Stage: stage, Conflict: conflicts[key]})
	}
	slices.SortFunc(entries, func(a, b IndexEntry) int { return strings.Compare(a.Path, b.Path) })
	return entries, nil
}
func (p *Provider) svnMerge(incoming nativeIdentity) error {
	_, err := p.runner.Run(p.root, "svn", "merge", "--accept", "postpone", svnURL(incoming), p.root)
	if err != nil {
		entries, inspect := p.IndexEntries()
		if inspect != nil {
			return inspect
		}
		if !slices.ContainsFunc(entries, func(e IndexEntry) bool { return e.Stage != 0 }) {
			return err
		}
	}
	return nil
}
func (p *Provider) svnObserveIntegration(incoming string) (IntegrationObservation, error) {
	id, err := decodeNative(incoming)
	if err != nil {
		return IntegrationObservation{}, err
	}
	entries, err := p.IndexEntries()
	if err != nil {
		return IntegrationObservation{}, err
	}
	out, err := p.runner.Run(p.root, "svn", "mergeinfo", "--show-revs", "merged", svnURL(id), svnLiteral(p.root))
	if err != nil {
		return IntegrationObservation{}, err
	}
	started := slices.Contains(strings.Fields(out), "r"+strconv.Itoa(id.Revision))
	for _, entry := range entries {
		started = started || entry.Stage != 0
	}
	lineage := hashValue(struct {
		Incoming, Mergeinfo string
		Entries             []IndexEntry
	}{incoming, out, entries})
	return IntegrationObservation{Started: started, Lineage: lineage, Entries: entries}, nil
}
