package testkit

import (
	"fmt"
	"strconv"
	"strings"
)

// FrozenSnapshot 是冻结快照夹具身份：40 位 hex，单链冻结仓的 base。
const FrozenSnapshot = "0123456789abcdef0123456789abcdef01234567"

// FrozenTree 是 FrozenSnapshot 所指向提交的树身份（base 内容的冻结摘要）。
const FrozenTree = "0123456789abcdef0123456789abcdef01234568"

// FrozenGitRepo 是冻结场景的 Git 应答夹具：单链提交仓（链首即 base），按命令
// 与参数精确区分身份——rev-parse HEAD 是当前提交，<rev>^{tree} 是该提交的树
// 身份，merge-base 返回链上较早实参，区间计数＝链上距离（base==HEAD 如实为
// 0）。候选冻结生成独立提交，目标 HEAD 只随原生 merge 和 update-ref 推进。
// 未推进时应答与单提交仓一致。真实 git 行为（含排除
// 规则与 squash）由 internal/engine/vcs 的真仓冒烟覆盖。
type FrozenGitRepo struct {
	commits []string
	head    string
	trees   map[string]string
	objects map[string]string
	// sequence 是身份发生的单调计数：squash 截断链后仍不复用已出现的提交
	// 身份（悬空提交与新提交是不同对象）。
	sequence int
	// parents 是 commit-tree 造出的提交的父提交。
	parents map[string]string
}

func NewFrozenGitRepo() *FrozenGitRepo {
	repo := &FrozenGitRepo{trees: map[string]string{}, parents: map[string]string{}, objects: map[string]string{FrozenTree: "abcdef0123456789abcdef0123456789abcdef0123"}}
	repo.commits = append(repo.commits, FrozenSnapshot)
	repo.head = FrozenSnapshot
	repo.trees[FrozenSnapshot] = FrozenTree
	return repo
}

// Advance 提交一次内容变化：新提交与其树身份唯一入链并成为当前 HEAD，返回
// 新提交身份。
func (r *FrozenGitRepo) Advance() string {
	r.sequence++
	commit := fmt.Sprintf("%040d", r.sequence)
	r.commits = append(r.commits, commit)
	r.head = commit
	r.trees[commit] = fmt.Sprintf("%064d", r.sequence)
	r.objects[r.trees[commit]] = fmt.Sprintf("%040x", r.sequence+1000000)
	return commit
}

// CommitDetached 提交一次候选内容变化而不移动目标 HEAD：候选提交入链（对
// diff/树摘要可见），HEAD 保持原提交。
func (r *FrozenGitRepo) CommitDetached() string {
	target := r.head
	commit := r.Advance()
	r.head = target
	return commit
}

func (r *FrozenGitRepo) indexOf(rev string) (int, bool) {
	for i, commit := range r.commits {
		if strings.EqualFold(commit, rev) {
			return i, true
		}
	}
	return 0, false
}

func (r *FrozenGitRepo) Run(dir, command string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	if command != "git" {
		return "", fmt.Errorf("frozen git fixture: unexpected command %s %s", command, joined)
	}
	head := r.head
	switch {
	case joined == "rev-parse --show-toplevel":
		return dir, nil
	case joined == "rev-parse HEAD":
		return head, nil
	case len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify" && strings.HasSuffix(args[2], "^{commit}"):
		rev := strings.TrimSuffix(args[2], "^{commit}")
		if _, ok := r.indexOf(rev); ok {
			return rev, nil
		}
		return "", fmt.Errorf("frozen git fixture: unknown commit %s", rev)
	case len(args) == 2 && args[0] == "rev-parse" && strings.HasSuffix(args[1], "^{tree}"):
		if tree, ok := r.trees[strings.ToLower(strings.TrimSuffix(args[1], "^{tree}"))]; ok {
			return tree, nil
		}
		return "", fmt.Errorf("frozen git fixture: unknown commit %s", args[1])
	case len(args) == 3 && args[0] == "merge-base":
		a, aok := r.indexOf(args[1])
		b, bok := r.indexOf(args[2])
		if !aok || !bok {
			return "", fmt.Errorf("frozen git fixture: unknown commit in %s", joined)
		}
		if a <= b {
			return r.commits[a], nil
		}
		return r.commits[b], nil
	case joined == "status --porcelain=v1 -z --no-renames --untracked-files=all":
		return "", nil
	case joined == "ls-files --others --exclude-standard -z":
		return "", nil
	case len(args) == 7 && strings.Join(args[:5], " ") == "diff --cached --name-only --no-renames -z" && args[6] == "--",
		len(args) == 6 && strings.Join(args[:4], " ") == "diff --name-only --no-renames -z" && args[5] == "--":
		source := strings.ToLower(args[len(args)-2])
		if source == "head" {
			source = head
		}
		if tree, ok := r.trees[source]; ok {
			source = tree
		}
		object, ok := r.objects[source]
		if !ok {
			return "", fmt.Errorf("frozen git fixture: unknown diff source %s", args[len(args)-2])
		}
		if object != r.objects[r.trees[head]] {
			return "app.go\x00", nil
		}
		return "", nil
	case len(args) == 4 && args[0] == "ls-tree" && args[1] == "-r" && args[2] == "-z":
		identity := strings.ToLower(args[3])
		if identity == "head" {
			identity = head
		}
		if tree, ok := r.trees[identity]; ok {
			identity = tree
		}
		object, ok := r.objects[identity]
		if !ok {
			return "", fmt.Errorf("frozen git fixture: unknown tree identity %s", args[3])
		}
		return "100644 blob " + object + "\tapp.go\x00", nil
	case len(args) == 8 && strings.Join(args[:5], " ") == "diff --raw --no-abbrev --no-renames -z" && args[7] == "--":
		object := func(identity string) (string, bool) {
			if tree, ok := r.trees[identity]; ok {
				identity = tree
			}
			entry, ok := r.objects[identity]
			return entry, ok
		}
		base, baseExists := object(args[5])
		next, nextExists := object(args[6])
		if !baseExists || !nextExists {
			return "", fmt.Errorf("frozen git fixture: unknown diff endpoint %v", args)
		}
		if base == next {
			return "", nil
		}
		return ":100644 100644 " + base + " " + next + " M\x00app.go\x00", nil
	case joined == "write-tree":
		// index 始终干净，暂存树＝HEAD 提交的树。
		return r.trees[head], nil
	case len(args) == 3 && args[0] == "merge" && args[1] == "--ff-only":
		if _, ok := r.indexOf(args[2]); !ok {
			return "", fmt.Errorf("frozen git fixture: unknown merge source %s", args[2])
		}
		r.head = args[2]
		return "", nil
	case joined == "config --type=bool --default=false commit.gpgSign":
		return "false", nil
	case len(args) == 6 && args[0] == "commit-tree" && strings.HasSuffix(args[1], "^{tree}") && args[2] == "-p" && args[4] == "-m":
		// 压缩第一步：以原树和新父提交造一个还没有引用的提交。
		tree, ok := r.trees[strings.TrimSuffix(args[1], "^{tree}")]
		if _, known := r.indexOf(args[3]); !ok || !known {
			return "", fmt.Errorf("frozen git fixture: unknown commit in %s", joined)
		}
		r.sequence++
		commit := fmt.Sprintf("%040d", r.sequence)
		r.trees[commit], r.parents[commit] = tree, args[3]
		return commit, nil
	case len(args) == 4 && args[0] == "update-ref" && args[1] == "HEAD":
		// 压缩第二步：HEAD 从原提交移到新提交，链上只留新提交及其祖先。
		parent, ok := r.indexOf(r.parents[args[2]])
		if !ok || args[3] != r.head {
			return "", fmt.Errorf("frozen git fixture: cannot move HEAD: %s", joined)
		}
		r.commits, r.head = append(r.commits[:parent+1], args[2]), args[2]
		return "", nil
	case len(args) == 3 && args[0] == "rev-list" && args[1] == "--count":
		base, tip, ok := strings.Cut(args[2], "..")
		if !ok {
			return "", fmt.Errorf("frozen git fixture: unexpected range %s", args[2])
		}
		bi, bok := r.indexOf(base)
		hi, hok := r.indexOf(tip)
		if !bok || !hok || hi < bi {
			return "", fmt.Errorf("frozen git fixture: not an ancestor range %s", args[2])
		}
		return strconv.Itoa(hi - bi), nil
	}
	return "", fmt.Errorf("frozen git fixture: unexpected command git %s", joined)
}

func (r *FrozenGitRepo) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	out, err := r.Run(dir, command, args...)
	return []byte(out), err
}
