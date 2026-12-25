package vcs

import "testing"

// StagedOnly 报告未提交内容是否恰为纯暂存形态：porcelain 主体非空且每条都
// 是已暂存差异（index 侧非空、工作区侧为空、无未跟踪）。未暂存或未跟踪的
// 用户修改不属于它。
func (p *Provider) StagedOnly() (bool, error) {
	if p.name != "git" {
		paths, err := p.ChangedPaths()
		return len(paths) > 0, err
	}
	pending, err := p.Status()
	if err != nil {
		return false, err
	}
	_, staged := gitStatusState(pending)
	return staged, nil
}

func mustP4Client(t *testing.T, p *Provider) string {
	t.Helper()
	client, err := p.p4Client()
	if err != nil {
		t.Fatal(err)
	}
	return client
}
