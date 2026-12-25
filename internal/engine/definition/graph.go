package definition

import (
	"sort"
)

// 本文件校验依赖存在、无循环与可达性。
// checkRefs 在定序前拒绝悬空依赖，确保错误不会被误报为循环。
func checkRefs(steps []CompiledStep, index map[StepID]int) error {
	for i := range steps {
		cs := &steps[i]
		for _, d := range cs.Header.Dependencies {
			if _, ok := index[d]; !ok {
				return invariantError(`step %q: dependency %q not found`, cs.Header.ID, d)
			}
		}
	}
	return nil
}

// computeOrdinals 以确定性 Kahn 拓扑序派生 ordinal：每轮从 ready 集合
// （全部依赖已定序的步骤）中取 (nodeID, stepID) 字典序最小者。ordinal 是
// 图性质的函数，与输入 assembly 顺序无关——这是 assembly 顺序不泄漏进
// 制品的关键。无法收敛即存在依赖循环，报出卡住的步骤集合。
func computeOrdinals(steps []CompiledStep) (map[StepID]int, error) {
	assigned := make(map[StepID]int, len(steps))
	for len(assigned) < len(steps) {
		pick := -1
		for i := range steps {
			if _, ok := assigned[steps[i].Header.ID]; ok {
				continue
			}
			ready := true
			for _, d := range steps[i].Header.Dependencies {
				if _, ok := assigned[d]; !ok {
					ready = false
					break
				}
			}
			if !ready {
				continue
			}
			if pick < 0 || stepKeyLess(steps[i].Header, steps[pick].Header) {
				pick = i
			}
		}
		if pick < 0 {
			var stuck []string
			for i := range steps {
				if _, ok := assigned[steps[i].Header.ID]; !ok {
					stuck = append(stuck, string(steps[i].Header.ID))
				}
			}
			sort.Strings(stuck)
			return nil, invariantError("dependency cycle among steps %v", stuck)
		}
		assigned[steps[pick].Header.ID] = len(assigned)
	}
	return assigned, nil
}

// stepKeyLess 是 ready 候选选择的字典序键：(nodeID, stepID)。
func stepKeyLess(a, b CompiledHeader) bool {
	if a.NodeID != b.NodeID {
		return a.NodeID < b.NodeID
	}
	return a.ID < b.ID
}

// checkReachable 校验可达性：根 = 入口节点内无依赖的步骤；沿依赖方向前向
// 传播，表内每一步都必须从某个根可达。入口节点之外的无依赖步骤、或挂在
// 断开分支上的步骤都是不可达步骤（拒绝条件之一）。
func checkReachable(entry NodeID, steps []CompiledStep) error {
	dependents := make(map[StepID][]StepID)
	var frontier []StepID
	entrySeen := false
	for i := range steps {
		h := steps[i].Header
		if h.NodeID == entry {
			entrySeen = true
			if len(h.Dependencies) == 0 {
				frontier = append(frontier, h.ID)
			}
		}
		for _, d := range h.Dependencies {
			dependents[d] = append(dependents[d], h.ID)
		}
	}
	if !entrySeen {
		return invariantError("entry node %q has no steps", entry)
	}
	if len(frontier) == 0 {
		return invariantError("entry node %q has no dependency-free step (graph roots required)", entry)
	}
	visited := make(map[StepID]bool, len(steps))
	for _, r := range frontier {
		visited[r] = true
	}
	for len(frontier) > 0 {
		cur := frontier[len(frontier)-1]
		frontier = frontier[:len(frontier)-1]
		for _, nxt := range dependents[cur] {
			if !visited[nxt] {
				visited[nxt] = true
				frontier = append(frontier, nxt)
			}
		}
	}
	var unreachable []string
	for i := range steps {
		if !visited[steps[i].Header.ID] {
			unreachable = append(unreachable, string(steps[i].Header.ID))
		}
	}
	if len(unreachable) > 0 {
		sort.Strings(unreachable)
		return invariantError("unreachable steps %v", unreachable)
	}
	return nil
}
