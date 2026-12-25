package vcs

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Tagged JSON keeps native field names, filetypes, View order and resolve data.
func (p *Provider) p4Args(args ...string) []string {
	prefix := []string{}
	if p.handle.Source != "" {
		if id, err := decodeNative(p.handle.Source); err == nil {
			prefix = append(prefix, "-p", id.Address, "-u", id.User)
			if id.Charset != "" {
				prefix = append(prefix, "-C", id.Charset)
			}
		}
	}
	if p.handle.Client != "" {
		prefix = append(prefix, "-c", p.handle.Client)
	}
	return append(prefix, args...)
}
func (p *Provider) p4Raw(input []byte, args ...string) ([]byte, error) {
	return p.runner.RunRaw(p.configRoot, "p4", input, p.p4Args(args...)...)
}
func (p *Provider) p4JSON(args ...string) ([]map[string]string, error) {
	return p.p4JSONInput(nil, args...)
}
func (p *Provider) p4JSONInput(input []byte, args ...string) ([]map[string]string, error) {
	body, commandErr := p.p4Raw(input, append([]string{"-ztag", "-Mj"}, args...)...)
	if commandErr != nil && len(body) == 0 {
		return nil, commandErr
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var records []map[string]string
	empty := false
	for {
		var raw map[string]any
		if err := decoder.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		record := map[string]string{}
		for key, value := range raw {
			record[key] = fmt.Sprint(value)
		}
		if record["code"] == "error" || record["severity"] == "3" || record["severityformat"] == "error" {
			if record["generic"] == "17" {
				empty = true
				continue
			}
			return nil, fmt.Errorf("p4: %s", record["data"])
		}
		if record["code"] != "info" {
			records = append(records, record)
		}
	}
	if empty && len(records) == 0 {
		return nil, nil
	}
	return records, commandErr
}
func p4List(record map[string]string, prefix string) []string {
	var values []string
	for i := 0; ; i++ {
		value, ok := record[prefix+strconv.Itoa(i)]
		if !ok {
			break
		}
		values = append(values, value)
	}
	return values
}
func viewFields(row string) []string {
	var fields []string
	var value strings.Builder
	quoted := false
	for _, r := range row {
		if r == '"' {
			quoted = !quoted
			continue
		}
		if (r == ' ' || r == '\t') && !quoted {
			if value.Len() > 0 {
				fields = append(fields, value.String())
				value.Reset()
			}
		} else {
			value.WriteRune(r)
		}
	}
	if value.Len() > 0 {
		fields = append(fields, value.String())
	}
	return fields
}
func viewRow(left, right string) string {
	return strconv.Quote(left) + " " + strconv.Quote(right)
}
func normalizeP4View(view []string, client string, h WorkspaceHandle) []string {
	var result []string
	for _, row := range view {
		fields := viewFields(row)
		if len(fields) != 2 {
			result = append(result, row)
			continue
		}
		left := fields[0]
		marker := ""
		if strings.ContainsAny(left[:1], "-+&") {
			marker, left = left[:1], left[1:]
		}
		bound := Provider{handle: h}
		left = marker + bound.p4Origin(left)
		right := strings.Replace(fields[1], "//"+client+"/", "//project/", 1)
		result = append(result, viewRow(left, right))
	}
	return result
}

// p4RootsClient reports whether the current client, which leaves no marker on
// disk, is rooted at the project. Without a configured, reachable server there
// is no current client; p4 itself would spend seconds looking for its default
// server name.
func (p *Provider) p4RootsClient() bool {
	server, err := p.p4Raw(nil, "set", "-q", "P4PORT")
	if err != nil || len(server) == 0 {
		return false
	}
	info, err := p.p4JSON("info")
	return err == nil && len(info) == 1 && info[0]["clientRoot"] != "" && SamePath(info[0]["clientRoot"], p.root)
}

func (p *Provider) p4Spec() (map[string]string, error) {
	client := p.handle.Client
	if client == "" {
		records, err := p.p4JSON("info")
		if err != nil {
			return nil, err
		}
		if len(records) != 1 {
			return nil, fmt.Errorf("P4 info is not unique")
		}
		client = records[0]["clientName"]
	}
	records, err := p.p4JSON("client", "-o", client)
	if err != nil {
		return nil, err
	}
	if len(records) != 1 {
		return nil, fmt.Errorf("P4 client spec is not unique")
	}
	return records[0], nil
}
func (p *Provider) p4Resolve(revision string) (string, error) {
	return p.p4ResolveAt(revision, p.root)
}

func (p *Provider) p4ResolveAt(revision, workspace string) (string, error) {
	info, err := p.p4JSON("info")
	if err != nil {
		return "", err
	}
	if len(info) != 1 {
		return "", fmt.Errorf("P4 server identity is not unique")
	}
	spec, err := p.p4Spec()
	if err != nil {
		return "", err
	}
	if !SamePath(spec["Root"], workspace) {
		return "", fmt.Errorf("P4 client root differs from bound workspace")
	}
	client := spec["Client"]
	view := p4List(spec, "View")
	canonical := normalizeP4View(view, client, p.handle)
	address := "perforce:1666"
	if p.handle.Source != "" {
		source, err := decodeNative(p.handle.Source)
		if err != nil {
			return "", err
		}
		address = source.Address
		if spec["Stream"] != "" {
			for i, row := range canonical {
				fields := viewFields(row)
				if len(fields) == 2 {
					fields[0] = strings.Replace(fields[0], spec["Stream"]+"/", source.Stream+"/", 1)
					canonical[i] = viewRow(fields[0], fields[1])
				}
			}
		}
	} else {
		setting, err := p.p4Raw(nil, "set", "-q", "P4PORT")
		if err != nil {
			return "", err
		}
		if value := strings.TrimSpace(string(setting)); value != "" {
			var found bool
			address, found = strings.CutPrefix(value, "P4PORT=")
			if !found || address == "" {
				return "", fmt.Errorf("P4 connection setting is incomplete")
			}
		}
	}
	rev := 0
	if revision != "" {
		rev, err = strconv.Atoi(revision)
		if err != nil {
			return "", err
		}
	} else {
		// cstat orders native changes and includes deleted revisions. Only the
		// have prefix selects complete material, not a historical sync cursor:
		// absent paths can make later removals have with equivalent material.
		changes, err := p.p4JSON("cstat", "//"+client+"/...")
		if err != nil {
			return "", err
		}
		for _, change := range changes {
			if change["status"] != "have" {
				break
			}
			synced, err := strconv.Atoi(change["change"])
			if err != nil {
				return "", err
			}
			rev = max(rev, synced)
		}
	}
	if rev < 1 {
		return "", fmt.Errorf("P4 workspace has no submitted snapshot")
	}
	repository := info[0]["serverID"]
	if repository == "" {
		repository = info[0]["serverAddress"]
	}
	identity := nativeIdentity{Provider: "p4", Repository: repository, Scope: hashValue(view), Revision: rev, Address: address, User: info[0]["userName"], Client: client, View: canonical, ActualView: view, LineEnd: spec["LineEnd"], Charset: info[0]["clientCharset"], Stream: spec["Stream"], Depot: p.handle.Depot}
	if identity.Stream != "" {
		stream, err := p.p4JSON("stream", "-o", identity.Stream)
		if err != nil {
			return "", err
		}
		if len(stream) != 1 {
			return "", fmt.Errorf("P4 stream spec is not unique")
		}
		semantic := map[string]any{}
		for _, field := range []string{"ParentView", "Paths", "Remapped", "Ignored"} {
			semantic[field] = p4List(stream[0], field)
			if stream[0][field] != "" {
				semantic[field] = stream[0][field]
			}
		}
		encoded, _ := json.Marshal(semantic)
		identity.StreamSpec = string(encoded)
	}
	files, err := p.p4JSON("fstat", "-Om", "-Op", "-Ol", "//"+client+"/...@"+strconv.Itoa(rev))
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if file["depotFile"] == "" {
			continue
		}
		logical := strings.TrimPrefix(file["clientFile"], "//"+client+"/")
		if logical == file["clientFile"] {
			relative, err := filepath.Rel(p.root, file["clientFile"])
			if err != nil {
				return "", err
			}
			logical = filepath.ToSlash(relative)
		}
		origin := p.p4Origin(file["depotFile"])
		identity.Files = append(identity.Files, nativeAddress{Depot: file["depotFile"], Path: logical, Origin: origin})
	}
	slices.SortFunc(identity.Files, func(a, b nativeAddress) int { return strings.Compare(a.Depot, b.Depot) })
	return encodeNative(identity), nil
}
func (p *Provider) p4Identity(id nativeIdentity) *Provider {
	bound := *p
	bound.handle.Source = encodeNative(id)
	return &bound
}

// p4FileSpec writes a path as a file argument.
var p4FileSpec = strings.NewReplacer("@", "%40", "#", "%23", "*", "%2A", "%", "%25")

func (p *Provider) p4Entries(id nativeIdentity) (map[string]string, error) {
	entries := map[string]string{".": entryValue(nativeEntry{Kind: "view", View: id.View, LineEnd: id.LineEnd, Charset: id.Charset, StreamSpec: id.StreamSpec})}
	if len(id.Files) == 0 {
		return entries, nil
	}
	bound := p.p4Identity(id)
	files := map[string]map[string]string{}
	var input strings.Builder
	for _, address := range id.Files {
		if _, exists := files[address.Depot]; !exists {
			files[address.Depot] = nil
			input.WriteString(address.Depot + "@" + strconv.Itoa(id.Revision) + "\n")
		}
	}
	records, err := bound.p4JSONInput([]byte(input.String()), "-x", "-", "files")
	if err != nil {
		return nil, err
	}
	for _, file := range records {
		if prior, exists := files[file["depotFile"]]; !exists || prior != nil {
			return nil, fmt.Errorf("P4 immutable file address is not unique")
		}
		files[file["depotFile"]] = file
	}
	for _, address := range id.Files {
		file := files[address.Depot]
		if file == nil {
			return nil, fmt.Errorf("P4 immutable file address is not unique")
		}
		if file["action"] == "delete" || file["action"] == "move/delete" {
			continue
		}
		printed, err := bound.p4Raw(nil, "-G", "print", "-q", "-K", address.Depot+"#"+file["rev"])
		if err != nil {
			return nil, err
		}
		body, err := p4PrintContent(printed)
		if err != nil {
			return nil, err
		}

		value := nativeEntry{Kind: "file", Content: body, Filetype: file["type"], Origin: address.Origin}
		if prior, exists := entries[address.Path]; exists {
			var aggregate nativeEntry
			if err = json.Unmarshal([]byte(prior), &aggregate); err != nil {
				return nil, err
			}
			if len(aggregate.Layers) == 0 {
				aggregate = nativeEntry{Kind: "file", Layers: []nativeEntry{aggregate}}
			}
			aggregate.Layers = append(aggregate.Layers, value)
			entries[address.Path] = entryValue(aggregate)
		} else {
			entries[address.Path] = entryValue(value)
		}

	}
	return entries, nil
}

// P4's print records carry repository bytes without terminal text conversion.
func p4PrintContent(body []byte) ([]byte, error) {
	if len(body) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	var content []byte
	for len(body) > 0 {
		if body[0] != '{' {
			return nil, fmt.Errorf("invalid P4 print record")
		}
		body = body[1:]
		record := map[string]string{}
		for len(body) > 0 && body[0] != '0' {
			key, rest, err := p4PrintString(body)
			if err != nil {
				return nil, err
			}
			body = rest
			if len(body) > 0 && body[0] == 'i' {
				if len(body) < 5 {
					return nil, io.ErrUnexpectedEOF
				}
				body = body[5:]
				continue
			}
			value, rest, err := p4PrintString(body)
			if err != nil {
				return nil, err
			}
			record[string(key)], body = string(value), rest
		}
		if len(body) == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		body = body[1:]
		switch record["code"] {
		case "text", "binary":
			content = append(content, record["data"]...)
		case "stat", "info":
		case "error":
			return nil, fmt.Errorf("p4: %s", record["data"])
		default:
			return nil, fmt.Errorf("unexpected P4 print record code %q", record["code"])
		}
	}
	return content, nil
}

func p4PrintString(body []byte) ([]byte, []byte, error) {
	if len(body) < 5 {
		return nil, nil, io.ErrUnexpectedEOF
	}
	if body[0] != 's' {
		return nil, nil, fmt.Errorf("invalid P4 print string")
	}
	size := int64(binary.LittleEndian.Uint32(body[1:5]))
	if size > int64(len(body)-5) {
		return nil, nil, io.ErrUnexpectedEOF
	}
	return body[5 : 5+size], body[5+size:], nil
}

func (p *Provider) p4ChangedPaths() ([]string, error) {
	client, err := p.p4Client()
	if err != nil {
		return nil, err
	}
	records, err := p.p4JSON("reconcile", "-n", "//"+client+"/...")
	if err != nil {
		return nil, err
	}
	opened, err := p.p4JSON("opened", "//"+client+"/...")
	if err != nil {
		return nil, err
	}
	records = append(records, opened...)
	var paths []string
	for _, record := range records {
		native := record["clientFile"]
		if native == "" {
			continue
		}
		logical := strings.TrimPrefix(native, "//"+client+"/")
		if filepath.IsAbs(native) && !strings.HasPrefix(native, "//") {
			relative, e := filepath.Rel(p.root, native)
			if e != nil {
				return nil, e
			}
			logical = filepath.ToSlash(relative)
		}
		if !p.isRuntimeStatusPath(logical) || record["change"] != "" || record["action"] != "add" {
			paths = append(paths, logical)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}
func (p *Provider) p4Client() (string, error) {
	if p.handle.Client != "" {
		return p.handle.Client, nil
	}
	spec, err := p.p4Spec()
	if err != nil {
		return "", err
	}
	return spec["Client"], nil
}
func (p *Provider) p4Track(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	args := []string{"reconcile"}
	for _, path := range paths {
		args = append(args, materialPath(p.root, path))
	}
	_, err := p.p4Raw(nil, args...)
	return err
}

// p4Changes lists changes with their complete descriptions. Descriptions pass
// in UTF-8 whatever character set the client keeps its files in.
func (p *Provider) p4Changes(args ...string) ([]map[string]string, error) {
	return p.p4JSON(append([]string{"-Q", "utf8", "changes", "-l"}, args...)...)
}
func (p *Provider) p4Commit(message string, paths []string) error {
	client, err := p.p4Client()
	if err != nil {
		return err
	}
	pending, err := p.p4Changes("-s", "pending", "-c", client)
	if err != nil {
		return err
	}
	submitted := false
	for _, change := range pending {
		if strings.TrimSuffix(change["desc"], "\n") == message {
			if _, err = p.p4Raw(nil, "submit", "-c", change["change"]); err != nil {
				return err
			}
			submitted = true
			break
		}
	}
	if !submitted {
		spec := "Change: new\nClient: " + client + "\nDescription:\n\t" + strings.ReplaceAll(message, "\n", "\n\t") + "\nFiles:\n"
		opened, err := p.p4JSON("opened", "//"+client+"/...")
		if err != nil {
			return err
		}
		for _, file := range opened {
			logical := strings.TrimPrefix(file["clientFile"], "//"+client+"/")
			if slices.Contains(paths, logical) {
				spec += "\t" + file["depotFile"] + "\n"
			}
		}
		_, err = p.p4Raw([]byte(spec), "-Q", "utf8", "submit", "-i")
		if err != nil {
			return err
		}
	}
	changes, err := p.p4Changes("-s", "submitted", "-c", client, "//"+client+"/...")
	if err != nil {
		return err
	}
	for _, change := range changes {
		if strings.TrimSuffix(change["desc"], "\n") == message {
			return p.p4Synchronize(change["change"])
		}
	}
	return fmt.Errorf("P4 submit has no exact operation change")
}

func (p *Provider) p4Synchronize(revision string) error {
	client, err := p.p4Client()
	if err != nil {
		return err
	}
	_, err = p.p4Raw(nil, "sync", "//"+client+"/...@"+revision)
	if err != nil {
		return err
	}
	_, err = p.PrepareEditing(true)
	return err
}

func (p *Provider) p4Message(id nativeIdentity) (string, error) {
	records, err := p.p4Identity(id).p4JSON("-Q", "utf8", "describe", "-s", strconv.Itoa(id.Revision))
	if err != nil {
		return "", err
	}
	if len(records) != 1 || records[0]["status"] != "submitted" {
		return "", fmt.Errorf("P4 identity is not a submitted change")
	}
	return strings.TrimSuffix(records[0]["desc"], "\n"), nil
}
func (p *Provider) p4Ancestor(a, b nativeIdentity) error {
	if a.Revision > b.Revision {
		return fmt.Errorf("P4 source revision is beyond descendant")
	}
	for _, address := range a.Files {
		sources, err := p.p4Identity(a).p4JSON("files", address.Depot+"@"+strconv.Itoa(a.Revision))
		if err != nil {
			return err
		}
		if len(sources) != 1 {
			return fmt.Errorf("P4 ancestry source file is not unique")
		}
		sourceRevision, err := strconv.Atoi(sources[0]["rev"])
		if err != nil {
			return err
		}
		found := false
		for _, target := range b.Files {
			if address.Origin != target.Origin {
				continue
			}
			records, err := p.p4Identity(b).p4JSON("filelog", "-i", target.Depot+"@"+strconv.Itoa(b.Revision))
			if err != nil {
				return err
			}
			for _, record := range records {
				if record["depotFile"] == address.Depot {
					for key, value := range record {
						if strings.HasPrefix(key, "rev") {
							revision, _ := strconv.Atoi(value)
							found = found || revision >= sourceRevision
						}
					}
				}
				for key, value := range record {
					if strings.HasPrefix(key, "file") && value == address.Depot {
						end, err := strconv.Atoi(strings.TrimPrefix(record["erev"+strings.TrimPrefix(key, "file")], "#"))
						if err == nil && end >= sourceRevision {
							found = true
						}
					}
				}
			}
		}
		if !found {
			return fmt.Errorf("P4 snapshot lacks required native file lineage: %s", address.Path)
		}
	}
	if len(a.Files) == 0 && a.Scope != b.Scope {
		return fmt.Errorf("P4 empty snapshots have no unique cross-scope lineage")
	}
	return nil
}
func (p *Provider) p4Count(a, b nativeIdentity) (int, error) {
	if a.Scope != b.Scope {
		return 0, fmt.Errorf("P4 count requires one View scope")
	}
	records, err := p.p4Identity(b).p4JSON("changes", "-s", "submitted", "//"+b.Client+"/...@"+strconv.Itoa(a.Revision+1)+","+strconv.Itoa(b.Revision))
	return len(records), err
}
func formFields(record map[string]string, keys []string) string {
	var form strings.Builder
	for _, key := range keys {
		if value := record[key]; value != "" {
			form.WriteString(key + ": " + value + "\n")
		}
	}
	return form.String()
}
func (p *Provider) p4WorkspaceExists(workspace string, h WorkspaceHandle) (bool, error) {
	bound := p.At(workspace, h)
	records, err := bound.p4JSON("clients", "-e", h.Client)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(records, func(r map[string]string) bool { return r["client"] == h.Client }) {
		return false, nil
	}
	spec, err := bound.p4Spec()
	if err != nil {
		return false, err
	}
	if !SamePath(spec["Root"], workspace) {
		return false, fmt.Errorf("P4 registered client root differs")
	}
	if _, err := os.Stat(workspace); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}
func (p *Provider) p4WorkspaceRevision(h WorkspaceHandle, message string) (int, error) {
	changes, err := p.At(p.root, h).p4JSON("changes", "-l", "-s", "submitted", h.Depot+"/...")
	if err != nil {
		return 0, err
	}
	revision := 0
	for _, change := range changes {
		if strings.TrimSuffix(change["desc"], "\n") == message {
			if revision != 0 {
				return 0, fmt.Errorf("multiple P4 changes match one workspace operation")
			}
			revision, err = strconv.Atoi(change["change"])
			if err != nil {
				return 0, err
			}
		}
	}
	return revision, nil
}

func (p *Provider) p4CreateWorkspace(workspace string, id nativeIdentity, message string, h WorkspaceHandle) error {
	bound := p.At(workspace, h)
	original, err := p.p4Identity(id).p4JSON("client", "-o", id.Client)
	if err != nil {
		return err
	}
	if len(original) != 1 {
		return fmt.Errorf("P4 source client spec is not unique")
	}
	sourceSpec := map[string]string{"Client": h.Client, "Owner": id.User, "Root": workspace, "LineEnd": id.LineEnd, "Options": original[0]["Options"], "SubmitOptions": original[0]["SubmitOptions"]}
	// Workers edit files directly; reconcile opens only the declared delivery.
	// Native allwrite keeps synced files editable without changing their type.
	sourceSpec["Options"] = strings.Replace(sourceSpec["Options"], "noallwrite", "allwrite", 1)
	var view, branchView []string
	if h.Stream != "" {
		template, err := p.p4Identity(id).p4JSON("stream", "-o", id.Stream)
		if err != nil {
			return err
		}
		if len(template) != 1 {
			return fmt.Errorf("P4 parent stream spec is not unique")
		}
		spec := template[0]
		form := "Stream: " + h.Stream + "\nOwner: " + id.User + "\nName: " + h.Client + "\nParent: " + id.Stream + "\nType: task\nParentView: " + spec["ParentView"] + "\n"
		for _, key := range []string{"Paths", "Remapped", "Ignored"} {
			values := p4List(spec, key)
			if len(values) > 0 {
				form += key + ":\n"
				for _, line := range values {
					form += "\t" + line + "\n"
				}
			}
		}
		if _, err = bound.p4Raw([]byte(form), "stream", "-i"); err != nil {
			return err
		}
		sourceSpec["Stream"] = h.Stream
	} else {
		for viewIndex, row := range id.ActualView {
			fields := viewFields(row)
			if len(fields) != 2 {
				return fmt.Errorf("P4 View row is incomplete")
			}
			marker := ""
			left := fields[0]
			if strings.ContainsAny(left[:1], "-+&") {
				marker, left = left[:1], left[1:]
			}
			canonical := viewFields(id.View[viewIndex])
			if len(canonical) != 2 {
				return fmt.Errorf("P4 canonical View row is incomplete")
			}
			canonicalLeft := strings.TrimLeft(canonical[0], "-+&")
			target := h.Depot + "/" + strings.TrimPrefix(canonicalLeft, "//")
			view = append(view, viewRow(marker+target, strings.Replace(fields[1], "//"+id.Client+"/", "//"+h.Client+"/", 1)))
			branchMarker := marker
			if marker == "+" || marker == "&" {
				branchMarker = ""
			}
			branchView = append(branchView, viewRow(branchMarker+left, target))
		}
		form := "Branch: " + h.Branch + "\nOwner: " + id.User + "\nView:\n"
		for _, row := range branchView {
			form += "\t" + row + "\n"
		}
		if _, err := bound.p4Raw([]byte(form), "branch", "-i"); err != nil {
			return err
		}
	}
	form := formFields(sourceSpec, []string{"Client", "Owner", "Root", "LineEnd", "Options", "SubmitOptions", "Stream"})
	if len(view) > 0 {
		form += "View:\n"
		for _, row := range view {
			form += "\t" + row + "\n"
		}
	}
	if _, err = bound.p4Raw([]byte(form), "client", "-i"); err != nil {
		return err
	}
	created, err := p.p4WorkspaceRevision(h, message)
	if err != nil {
		return err
	}
	if created == 0 {
		args := []string{"populate", "-d", message}
		if h.Stream != "" {
			args = append(args, "-r", "-S", h.Stream, h.Depot+"/...@"+strconv.Itoa(id.Revision))
		} else {
			args = append(args, "-b", h.Branch, h.Depot+"/...@"+strconv.Itoa(id.Revision))
		}
		if _, err = bound.p4Raw(nil, args...); err != nil {
			return err
		}
		changes, err := bound.p4JSON("changes", "-s", "submitted", "-m", "1", h.Depot+"/...")
		if err != nil {
			return err
		}
		if len(changes) != 1 {
			return fmt.Errorf("P4 populated change is not unique")
		}
		created, _ = strconv.Atoi(changes[0]["change"])
	}
	if err = os.MkdirAll(workspace, 0755); err != nil {
		return err
	}
	_, err = bound.p4Raw(nil, "sync", "//"+h.Client+"/...@"+strconv.Itoa(created))
	return err
}
func (p *Provider) p4WorkspaceAbsent(workspace string, h WorkspaceHandle) (bool, error) {
	bound := p.At(workspace, h)
	clients, err := bound.p4JSON("clients", "-e", h.Client)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(clients, func(r map[string]string) bool { return r["client"] == h.Client }) {
		return false, nil
	}
	branches, err := bound.p4JSON("branches", "-e", h.Branch)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(branches, func(r map[string]string) bool { return r["branch"] == h.Branch }) {
		return false, nil
	}
	if h.Stream != "" {
		streams, err := bound.p4JSON("streams", h.Stream)
		if err != nil {
			return false, err
		}
		if len(streams) != 0 {
			return false, nil
		}
	}
	_, err = os.Stat(workspace)
	return os.IsNotExist(err), nil
}
func (p *Provider) p4CleanupWorkspace(workspace, message string, h WorkspaceHandle) error {
	bound := p.At(workspace, h)
	clients, err := bound.p4JSON("clients", "-e", h.Client)
	if err != nil {
		return err
	}
	exists := slices.ContainsFunc(clients, func(r map[string]string) bool { return r["client"] == h.Client })
	if exists {
		spec, err := bound.p4Spec()
		if err != nil {
			return err
		}
		if !SamePath(spec["Root"], workspace) {
			return fmt.Errorf("cleanup client differs from registered root")
		}
		if _, err = bound.p4Raw(nil, "revert", "//"+h.Client+"/..."); err != nil {
			return err
		}
		pending, err := bound.p4JSON("changes", "-s", "pending", "-c", h.Client)
		if err != nil {
			return err
		}
		for _, change := range pending {
			_, err = bound.p4Raw(nil, "shelve", "-d", "-c", change["change"])
			if err != nil && !strings.Contains(err.Error(), "No shelved files") {
				return err
			}
			if _, err = bound.p4Raw(nil, "change", "-d", change["change"]); err != nil {
				return err
			}
		}
		files, err := bound.p4JSON("files", h.Depot+"/...")
		if err != nil {
			return err
		}
		if slices.ContainsFunc(files, func(file map[string]string) bool {
			return file["action"] != "delete" && file["action"] != "move/delete"
		}) {
			if _, err = bound.p4Raw(nil, "delete", h.Depot+"/..."); err != nil {
				return err
			}
			if _, err = bound.p4Raw(nil, "submit", "-d", message); err != nil {
				return err
			}
		}
		if _, err = bound.p4Raw(nil, "sync", "//"+h.Client+"/...#none"); err != nil {
			return err
		}
		if _, err = bound.p4Raw(nil, "client", "-d", h.Client); err != nil {
			return err
		}
	}
	if h.Stream != "" {
		streams, err := bound.p4JSON("streams", h.Stream)
		if err != nil {
			return err
		}
		if len(streams) > 0 {
			if _, err = bound.p4Raw(nil, "stream", "-d", h.Stream); err != nil {
				return err
			}
		}
	} else {
		branches, err := bound.p4JSON("branches", "-e", h.Branch)
		if err != nil {
			return err
		}
		if len(branches) > 0 {
			if _, err = bound.p4Raw(nil, "branch", "-d", h.Branch); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(workspace)
}
func (p *Provider) p4Apply(id nativeIdentity, paths []string) error {
	entries, err := p.p4Entries(id)
	if err != nil {
		return err
	}
	currentIdentity, err := p.Resolve()
	if err != nil {
		return err
	}
	current, err := decodeNative(currentIdentity)
	if err != nil {
		return err
	}
	held, err := p.p4Entries(current)
	if err != nil {
		return err
	}
	var files []string
	for _, key := range paths {
		if key != "." {
			files = append(files, "//"+current.Client+"/"+p4FileSpec.Replace(key))
		}
	}
	if len(files) != 0 {
		if err := p.p4Restore(current, files, "-a", "-e", "-d"); err != nil {
			return err
		}
	}
	for _, key := range paths {
		if key == "." {
			if hashValue(id.View) != hashValue(current.View) || id.LineEnd != current.LineEnd || id.Charset != current.Charset || id.StreamSpec != current.StreamSpec {
				return fmt.Errorf("P4 promotion changes the bound View or translation")
			}
			continue
		}
		if entries[key] == held[key] {
			continue
		}
		// A borrowed workspace keeps its files writable, and P4 replaces or
		// deletes only read-only files. The next synchronization restores both.
		file := materialPath(p.root, key)
		if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() {
			if err := os.Chmod(file, info.Mode().Perm()&^0222); err != nil {
				return err
			}
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		var value nativeEntry
		if encoded := entries[key]; encoded != "" {
			if err = json.Unmarshal([]byte(encoded), &value); err != nil {
				return err
			}
		}
		wanted := p4Layers(value)
		for _, layer := range wanted {
			position := slices.IndexFunc(id.Files, func(a nativeAddress) bool { return a.Path == key && a.Origin == layer.Origin })
			if position < 0 {
				return fmt.Errorf("P4 artifact layer has no immutable native address")
			}
			source := id.Files[position]
			target := p.p4TargetAddress(source.Origin)
			if _, err = p.p4Raw(nil, "copy", "-v", source.Depot+"@"+strconv.Itoa(id.Revision), target); err != nil {
				return err
			}
		}
		for _, address := range current.Files {
			if address.Path != key {
				continue
			}
			if !slices.ContainsFunc(wanted, func(e nativeEntry) bool { return e.Origin == address.Origin }) {
				if _, err = p.p4Raw(nil, "delete", "-v", address.Depot); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// p4Restore closes the opened files, records the revision as the one held, then
// cleans the files that differ from it.
func (p *Provider) p4Restore(id nativeIdentity, files []string, clean ...string) error {
	revision := "@" + strconv.Itoa(id.Revision)
	list := []byte(strings.Join(files, "\n"))
	held := []byte(strings.Join(files, revision+"\n") + revision)
	for _, step := range []struct {
		files []byte
		args  []string
	}{{list, []string{"revert"}}, {held, []string{"sync", "-k"}}, {list, append([]string{"clean"}, clean...)}} {
		if _, err := p.p4Raw(step.files, append([]string{"-x", "-"}, step.args...)...); err != nil {
			return err
		}
	}
	_, err := p.PrepareEditing(true)
	return err
}

// p4Revert restores every source and keeps the files that P4 does not hold.
func (p *Provider) p4Revert(identity string) error {
	id, err := decodeNative(identity)
	if err != nil {
		return err
	}
	client, err := p.p4Client()
	if err != nil {
		return err
	}
	return p.p4Restore(id, []string{"//" + client + "/..."}, "-e", "-d")
}
func (p *Provider) p4TargetAddress(origin string) string {
	if p.handle.Depot == "" {
		return origin
	}
	if p.handle.Stream != "" {
		source, err := decodeNative(p.handle.Source)
		if err == nil {
			return p.handle.Depot + "/" + strings.TrimPrefix(origin, source.Stream+"/")
		}
	}
	return p.handle.Depot + "/" + strings.TrimPrefix(origin, "//")
}

func (p *Provider) p4Index() ([]IndexEntry, error) {
	identity, err := p.Resolve()
	if err != nil {
		return nil, err
	}
	entries, err := p.TreeEntries(identity)
	if err != nil {
		return nil, err
	}
	client, err := p.p4Client()
	if err != nil {
		return nil, err
	}
	opened, err := p.p4JSON("fstat", "-Or", "-Op", "//"+client+"/...")
	if err != nil {
		return nil, err
	}
	conflicts := map[string]string{}
	for _, file := range opened {
		logical := strings.TrimPrefix(file["clientFile"], "//"+client+"/")
		// A deleted file can still require a native branch or delete resolve.
		_, unresolved := file["unresolved"]
		if (file["action"] == "delete" || file["action"] == "move/delete") && !unresolved {
			delete(entries, logical)
			continue
		}
		if file["action"] != "" {
			body, err := workingBytes(materialPath(p.root, logical))
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			entries[logical] = entryValue(nativeEntry{Kind: "file", Content: body, Filetype: file["type"], Origin: p.p4Origin(file["depotFile"])})
		}
		var resolve map[string]string = map[string]string{}
		for key, value := range file {
			if strings.HasPrefix(key, "resolve") {
				resolve[key] = value
			}
		}
		if file["action"] != "" {
			var value nativeEntry
			_ = json.Unmarshal([]byte(entries[logical]), &value)
			value.Resolve = resolve
			value.Action = file["action"]
			entries[logical] = entryValue(value)
		}
		if unresolved {
			conflicts[logical] = hashValue(resolve)
		}
	}
	var result []IndexEntry
	for key, value := range entries {
		stage := 0
		if conflicts[key] != "" {
			stage = 1
		}
		result = append(result, IndexEntry{Path: key, Mode: entryMode(value), Object: entryObject(value), Metadata: value, Stage: stage, Conflict: conflicts[key]})
	}
	slices.SortFunc(result, func(a, b IndexEntry) int { return strings.Compare(a.Path, b.Path) })
	return result, nil
}
func (p *Provider) p4Pending(base, expected string) (Pending, error) {
	paths, err := p.ChangedPaths()
	if err != nil {
		return Pending{}, err
	}
	entries, err := p.IndexEntries()
	if err != nil {
		return Pending{}, err
	}
	result := Pending{Fingerprint: hashValue(entries), Clean: len(paths) == 0, Tracked: len(paths) > 0}
	baseEntries, err := p.TreeEntries(base)
	if err != nil {
		return result, err
	}
	current := map[string]string{}
	for _, entry := range entries {
		current[entry.Path] = entry.Metadata
	}
	for _, change := range p.entryChanges(baseEntries, current) {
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
		expectedChanges := p.entryChanges(baseEntries, want)
		client, err := p.p4Client()
		if err != nil {
			return result, err
		}
		opened, err := p.p4JSON("fstat", "-Or", "-Op", "//"+client+"/...")
		if err != nil {
			return result, err
		}
		equal := true
		prefix := true
		for _, change := range expectedChanges {
			if change.Path == "." {
				currentIdentity, err := p.Resolve()
				if err != nil {
					return result, err
				}
				currentID, _ := decodeNative(currentIdentity)
				equal = equal && hashValue(currentID.View) == hashValue(id.View) && currentID.LineEnd == id.LineEnd && currentID.Charset == id.Charset && currentID.StreamSpec == id.StreamSpec
				continue
			}
			var value nativeEntry
			if change.Metadata != "" {
				_ = json.Unmarshal([]byte(change.Metadata), &value)
			}
			layers := p4Layers(value)
			for _, layer := range layers {
				position := slices.IndexFunc(id.Files, func(a nativeAddress) bool { return a.Path == change.Path && a.Origin == layer.Origin })
				if position < 0 {
					return result, fmt.Errorf("P4 expected layer has no native source")
				}
				source := id.Files[position]
				target := p.p4TargetAddress(source.Origin)
				recordPosition := slices.IndexFunc(opened, func(r map[string]string) bool { return r["depotFile"] == target && r["action"] != "" })
				if recordPosition < 0 {
					equal = false
					continue
				}
				record := opened[recordPosition]
				equal = equal && record["type"] == layer.Filetype
				proven := false
				for key, address := range record {
					if strings.HasPrefix(key, "resolveFromFile") && address == source.Depot {
						end, _ := strconv.Atoi(record["resolveEndFromRev"+strings.TrimPrefix(key, "resolveFromFile")])
						files, err := p.p4Identity(id).p4JSON("files", source.Depot+"@"+strconv.Itoa(id.Revision))
						if err != nil {
							return result, err
						}
						if len(files) == 1 {
							revision, _ := strconv.Atoi(files[0]["rev"])
							action := record["resolveAction"+strings.TrimPrefix(key, "resolveFromFile")]
							proven = proven || end == revision && (action == "copy from" || action == "branch from")
						}
					}
				}
				equal = equal && proven
				prefix = prefix && proven && record["type"] == layer.Filetype
			}
			if change.Mode == "000000" {
				equal = equal && slices.ContainsFunc(opened, func(r map[string]string) bool {
					return strings.TrimPrefix(r["clientFile"], "//"+client+"/") == change.Path && (r["action"] == "delete" || r["action"] == "move/delete")
				})
			}
		}
		for _, path := range paths {
			if !slices.ContainsFunc(expectedChanges, func(c Change) bool { return c.Path == path }) {
				equal = false
				if slices.ContainsFunc(opened, func(record map[string]string) bool {
					return record["action"] != "" && strings.TrimPrefix(record["clientFile"], "//"+client+"/") == path
				}) {
					prefix = false
				}
			}
		}
		result.Equal = equal
		result.Prefix = prefix
	}

	return result, nil
}
func (p *Provider) p4Merge(incoming nativeIdentity) error {
	spec, err := p.p4Spec()
	if err != nil {
		return err
	}
	if incoming.Stream != "" && spec["Stream"] != "" {
		if _, err = p.p4JSON("integrate", "-S", incoming.Stream, "//"+spec["Client"]+"/...@"+strconv.Itoa(incoming.Revision)); err != nil {
			return err
		}
	} else {
		base, err := p.Resolve()
		if err != nil {
			return err
		}
		target, _ := decodeNative(base)
		for _, address := range incoming.Files {
			position := slices.IndexFunc(target.Files, func(a nativeAddress) bool { return a.Origin == address.Origin })
			targetPath := materialPath(p.root, address.Path)
			if position >= 0 {
				targetPath = target.Files[position].Depot
			}
			if _, err = p.p4JSON("integrate", address.Depot+"@"+strconv.Itoa(incoming.Revision), targetPath); err != nil {
				return err
			}
		}
	}
	_, err = p.p4JSON("resolve", "-am")
	return err
}
func (p *Provider) p4ObserveIntegration(base, incoming string) (IntegrationObservation, error) {
	id, err := decodeNative(incoming)
	if err != nil {
		return IntegrationObservation{}, err
	}
	entries, err := p.IndexEntries()
	if err != nil {
		return IntegrationObservation{}, err
	}
	client, err := p.p4Client()
	if err != nil {
		return IntegrationObservation{}, err
	}
	records, err := p.p4JSON("fstat", "-Or", "//"+client+"/...")
	if err != nil {
		return IntegrationObservation{}, err
	}
	started := false
	for _, record := range records {
		for key, value := range record {
			if strings.HasPrefix(key, "resolveFromFile") {
				started = started || slices.ContainsFunc(id.Files, func(a nativeAddress) bool { return a.Depot == value })
			}
		}

	}
	return IntegrationObservation{Started: started, Lineage: hashValue(records), Entries: entries}, nil
}
func (p *Provider) p4ResolveConflicts(paths []string) error {
	for _, path := range paths {
		target := materialPath(p.root, path)
		info, statErr := os.Lstat(target)
		if statErr != nil && !os.IsNotExist(statErr) {
			return statErr
		}
		exists := statErr == nil
		records, err := p.p4JSON("fstat", "-Or", target)
		if err != nil {
			return err
		}
		if len(records) != 1 {
			return fmt.Errorf("P4 conflict file is not unique")
		}
		for i, kind := range p4List(records[0], "resolveType") {
			if records[0]["resolveAction"+strconv.Itoa(i)] != "unresolved" || kind != "branch" && kind != "delete" {
				continue
			}
			choice := "-ay"
			if kind == "branch" && exists || kind == "delete" && !exists {
				choice = "-at"
			}
			// Accepting a branch replaces workspace bytes; retain the semantic edit.
			var content []byte
			if kind == "branch" && exists {
				content, err = workingBytes(target)
				if err != nil {
					return err
				}
			}
			_, resolveErr := p.p4Raw(nil, "resolve", "-A"+kind[:1], choice, target)
			if kind == "branch" && exists {
				if info.Mode()&os.ModeSymlink != 0 {
					if err = os.Remove(target); err != nil {
						return err
					}
					if err = os.Symlink(string(content), target); err != nil {
						return err
					}
				} else {
					if err = os.Chmod(target, info.Mode().Perm()); err != nil {
						return err
					}
					if err = os.WriteFile(target, content, info.Mode().Perm()); err != nil {
						return err
					}
				}
			}
			if resolveErr != nil {
				return resolveErr
			}
		}
		// Native edit records a semantic integration result for retained files.
		if exists {
			if _, err = p.p4Raw(nil, "edit", target); err != nil {
				return err
			}
		}
		if _, err := p.p4Raw(nil, "resolve", "-e", "-ay", target); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) p4Origin(address string) string {
	if p.handle.Depot == "" || !strings.HasPrefix(address, p.handle.Depot+"/") {
		return address
	}
	if p.handle.Stream != "" {
		source, err := decodeNative(p.handle.Source)
		if err == nil {
			return source.Stream + "/" + strings.TrimPrefix(address, p.handle.Depot+"/")
		}
	}
	return "//" + strings.TrimPrefix(address, p.handle.Depot+"/")
}

func p4Layers(value nativeEntry) []nativeEntry {
	if len(value.Layers) == 0 && value.Kind != "" {
		return []nativeEntry{value}
	}
	return value.Layers
}
