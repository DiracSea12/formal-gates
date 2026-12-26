package vcs

import "fmt"

// RestoreSteps tells the user how to undo what a run changed since base, in the
// order to follow: first the uncommitted files, then the commits up to head.
func (p *Provider) RestoreSteps(base, head string, pending bool) ([]string, error) {
	var uncommitted, committed string
	switch p.name {
	case "git":
		uncommitted = "收起没有提交的改动（以后可用 `git stash pop` 取回）：`git stash push --include-untracked -- <文件>`"
		committed = fmt.Sprintf("撤销已经提交的改动（新增撤销提交，不改历史）：`git revert --no-edit %s..%s`", base, head)
	case "svn":
		from, to, err := nativeRevisions(base, head)
		if err != nil {
			return nil, err
		}
		uncommitted = "放弃没有提交的改动（不能取回，要留的先另存）：`svn revert <文件>`，新建的文件再手动删除"
		committed = fmt.Sprintf("撤销已经提交的改动（其间有别人的提交时也会一起撤销，先用 `svn log` 核对）：依次执行 `svn update`、`svn merge -r %d:%d .`、`svn commit -m \"Undo changes\"`", to, from)
	case "p4":
		from, to, err := nativeRevisions(base, head)
		if err != nil {
			return nil, err
		}
		client, err := p.p4Client()
		if err != nil {
			return nil, err
		}
		files := fmt.Sprintf(`"//%s/...@%d,@%d"`, client, from+1, to)
		uncommitted = "放弃没有提交的改动（不能取回，要留的先另存）：依次执行 `p4 revert -w <文件>`、`p4 clean <文件>`"
		// Development leaves files writable, and P4 undoes only read-only ones.
		committed = fmt.Sprintf("撤销已经提交的改动（其间有别人的提交时也会一起撤销，先用 `p4 changes` 核对）：依次执行 `p4 sync -f %s`、`p4 undo %s`、`p4 submit -d \"Undo changes\"`", files, files)
	}
	var steps []string
	if pending {
		steps = append(steps, uncommitted)
	}
	if base != head {
		steps = append(steps, committed)
	}
	return steps, nil
}

func nativeRevisions(base, head string) (int, int, error) {
	from, err := decodeNative(base)
	if err != nil {
		return 0, 0, err
	}
	to, err := decodeNative(head)
	return from.Revision, to.Revision, err
}
