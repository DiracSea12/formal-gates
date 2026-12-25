package vcs

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// WorkspaceHandle names the native resources owned by one registered workspace.
// It is comparable so the original intent and resource registry bind exact values.
type WorkspaceHandle struct {
	URL    string `json:"url,omitempty"`
	Client string `json:"client,omitempty"`
	Branch string `json:"branch,omitempty"`
	Stream string `json:"stream,omitempty"`
	Depot  string `json:"depot,omitempty"`
	Source string `json:"source,omitempty"`
}

type nativeIdentity struct {
	Provider   string          `json:"provider"`
	Repository string          `json:"repository"`
	Scope      string          `json:"scope"`
	Revision   int             `json:"revision"`
	Address    string          `json:"address,omitempty"`
	User       string          `json:"user,omitempty"`
	Client     string          `json:"client,omitempty"`
	View       []string        `json:"view,omitempty"`
	ActualView []string        `json:"actualView,omitempty"`
	LineEnd    string          `json:"lineEnd,omitempty"`
	Charset    string          `json:"charset,omitempty"`
	Stream     string          `json:"stream,omitempty"`
	StreamSpec string          `json:"streamSpec,omitempty"`
	Depot      string          `json:"depot,omitempty"`
	Files      []nativeAddress `json:"files,omitempty"`
}

type nativeAddress struct{ Depot, Path, Origin string }

func NewNative(root, name string, runner Runner) *Provider {
	p := New(root, runner)
	p.name = strings.ToLower(name)
	return p
}
func (p *Provider) Name() string {
	return p.name
}

// BindIdentity resolves a native revision once at Start. Later operations
// consume only the verified immutable identity.
func (p *Provider) BindIdentity(identity string) (string, error) {
	if p.name == "git" {
		identity = strings.TrimSpace(identity)
		if !gitIdentityPattern.MatchString(identity) {
			resolved, err := p.runner.Run(p.root, "git", "rev-parse", "--verify", "--end-of-options", identity+"^{commit}")
			if err != nil {
				return "", fmt.Errorf("invalid git snapshot identity %q: cannot resolve to a unique commit: %w", identity, err)
			}
			identity = strings.TrimSpace(resolved)
		}
		return strings.ToLower(identity), p.Verify(identity)
	}
	if strings.HasPrefix(identity, "native:") {
		return identity, p.Verify(identity)
	}
	if _, err := strconv.Atoi(identity); err != nil {
		return "", fmt.Errorf("%s requires a revision or scoped native identity", p.name)
	}
	return p.nativeResolve(identity)
}
func encodeNative(id nativeIdentity) string {
	b, _ := json.Marshal(id)
	return "native:" + base64.RawURLEncoding.EncodeToString(b)
}

func decodeNative(identity string) (nativeIdentity, error) {
	var id nativeIdentity
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(identity, "native:"))
	if err != nil {
		return id, err
	}
	if err = json.Unmarshal(b, &id); err != nil {
		return id, err
	}
	if id.Provider != "svn" && id.Provider != "p4" || id.Repository == "" || id.Scope == "" || id.Revision < 1 {
		return id, fmt.Errorf("incomplete native snapshot identity")
	}
	return id, nil
}

// Revision writes a snapshot identity as its version control system shows it.
func Revision(identity string) string {
	id, err := decodeNative(identity)
	switch {
	case err != nil:
		return identity
	case id.Provider == "svn":
		return "r" + strconv.Itoa(id.Revision)
	}
	return "change " + strconv.Itoa(id.Revision)
}

// ShortRevision is Revision for a line of text: a Git hash is abbreviated.
func ShortRevision(identity string) string {
	if _, err := decodeNative(identity); err == nil {
		return Revision(identity)
	}
	return identity[:min(12, len(identity))]
}

// PlanWorkspace derives native names before any write. Resource IDs already
// provide ownership and uniqueness; no second resource index is needed.
func PlanWorkspace(name, source, run, id string) WorkspaceHandle {
	handle := WorkspaceHandle{Source: source}
	identity, err := decodeNative(source)
	if err != nil {
		return handle
	}
	switch name {
	case "svn":
		handle.URL = identity.Address + "/formal-gates-" + run + "-" + id
	case "p4":
		handle.Client = "fg-" + run + "-" + id
		handle.Branch = handle.Client + "-branch"
		if identity.Stream != "" {
			depot, _, _ := strings.Cut(strings.TrimPrefix(identity.Stream, "//"), "/")
			handle.Stream = "//" + depot + "/" + handle.Client
			handle.Depot = handle.Stream
		} else {
			for _, row := range identity.ActualView {
				fields := viewFields(row)
				if len(fields) == 2 {
					depot, _, _ := strings.Cut(strings.TrimLeft(fields[0], "-+&/"), "/")
					handle.Depot = "//" + depot + "/.formal-gates/" + run + "/" + id
					break
				}
			}
		}
	}
	return handle
}
func (p *Provider) nativeResolve(revision string) (string, error) {
	if p.name == "svn" {
		return p.svnResolve(revision)
	}
	if p.name == "p4" {
		return p.p4Resolve(revision)
	}
	return "", fmt.Errorf("unsupported VCS %q", p.name)
}
func (p *Provider) nativeRoot() error {
	_, err := p.nativeResolve("")
	return err
}
func (p *Provider) nativeVerify(identity string) error {
	id, err := decodeNative(identity)
	if err != nil {
		return err
	}
	if id.Provider != p.name {
		return fmt.Errorf("snapshot provider differs from %s", p.name)
	}
	current, err := p.nativeResolve("")
	if err != nil {
		return err
	}
	bound, err := decodeNative(current)
	if err != nil {
		return err
	}
	if bound.Repository != id.Repository {
		return fmt.Errorf("snapshot repository differs from bound workspace")
	}
	_, err = p.nativeEntries(identity)
	return err
}
func (p *Provider) nativeStatus() (string, error) {
	paths, err := p.ChangedPaths()
	if err != nil {
		return "", err
	}

	return strings.Join(paths, "\n"), nil
}
func (p *Provider) nativeChangedPaths() ([]string, error) {
	if p.name == "svn" {
		return p.svnChangedPaths()
	}
	return p.p4ChangedPaths()
}
func (p *Provider) nativeTrack(paths []string) error {
	if p.name == "svn" {
		return p.svnTrack(paths)
	}
	return p.p4Track(paths)
}

func (p *Provider) nativeCommit(message string, paths []string) error {
	if p.name == "svn" {
		return p.svnCommit(message, paths)
	}
	return p.p4Commit(message, paths)
}
func (p *Provider) snapshotIdentity(identity string) (nativeIdentity, error) {
	if identity == "HEAD" {
		var err error
		identity, err = p.Resolve()
		if err != nil {
			return nativeIdentity{}, err
		}
	}
	id, err := decodeNative(identity)
	if err != nil {
		return nativeIdentity{}, err
	}
	if id.Provider != p.name {
		return nativeIdentity{}, fmt.Errorf("snapshot provider mismatch")
	}
	return id, nil
}

func (p *Provider) nativeEntries(identity string) (map[string]string, error) {
	id, err := p.snapshotIdentity(identity)
	if err != nil {
		return nil, err
	}
	if p.name == "svn" {
		return p.svnEntries(id)
	}
	return p.p4Entries(id)
}
func (p *Provider) nativeMessage(identity string) (string, error) {
	id, err := decodeNative(identity)
	if err != nil {
		return "", err
	}
	if p.name == "svn" {
		return p.svnMessage(id)
	}
	return p.p4Message(id)
}
func (p *Provider) nativeAncestor(base, head string) error {
	a, err := decodeNative(base)
	if err != nil {
		return err
	}
	b, err := decodeNative(head)
	if err != nil {
		return err
	}
	if a.Provider != p.name || b.Provider != p.name || a.Repository != b.Repository {
		return fmt.Errorf("native lineage repository mismatch")
	}
	if base == head {
		return nil
	}
	if p.name == "svn" {
		return p.svnAncestor(a, b)
	}
	return p.p4Ancestor(a, b)
}
func (p *Provider) nativeCount(base, head string) (int, error) {
	a, err := decodeNative(base)
	if err != nil {
		return 0, err
	}
	b, err := decodeNative(head)
	if err != nil {
		return 0, err
	}
	if p.name == "svn" {
		return p.svnCount(a, b)
	}
	return p.p4Count(a, b)
}
func (p *Provider) nativeApply(identity string, paths []string) error {
	id, err := decodeNative(identity)
	if err != nil {
		return err
	}
	if p.name == "svn" {
		return p.svnApply(id, paths)
	}
	return p.p4Apply(id, paths)
}
func (p *Provider) nativeRevert(identity string) error {
	if p.name == "p4" {
		return p.p4Revert(identity)
	}
	if _, err := p.runner.Run(p.root, "svn", "revert", "--recursive", svnLiteral(p.root)); err != nil {
		return err
	}
	return p.Synchronize(identity)
}
func (p *Provider) nativeIndex() ([]IndexEntry, error) {
	if p.name == "svn" {
		return p.svnIndex()
	}
	return p.p4Index()
}
func (p *Provider) nativeMerge(incoming string) error {
	id, err := decodeNative(incoming)
	if err != nil {
		return err
	}
	if p.name == "svn" {
		return p.svnMerge(id)
	}
	return p.p4Merge(id)
}
