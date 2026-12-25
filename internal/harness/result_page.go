package harness

import (
	"encoding/json"
	"fmt"
)

// toolResultLimit is the serialized size that every host shows whole. Codex
// keeps 10,000 tokens of a function result, about 40,000 bytes.
const toolResultLimit = 36000

// pageContentLimit leaves room for the fields around the paged items.
const pageContentLimit = toolResultLimit - 2000

// resultPage selects whole items of an ordered result, numbered from 1. It
// ends where the tool result is full or at the last requested item.
type resultPage struct{ from, to, last, total int }

func pageOf(total, from, to, limit int, size func(item int) int) (resultPage, error) {
	if from == 0 {
		from = 1
	}
	if to == 0 {
		to = total
	}
	if from > max(total, 1) || to > total || total > 0 && to < from {
		return resultPage{}, fmt.Errorf("from、to 超出范围，共 %d 项", total)
	}
	page := resultPage{from: from, to: to, last: to, total: total}
	used := 0
	for item := from; item <= to; item++ {
		used += size(item)
		if used > limit && item > from {
			page.to = item - 1
			break
		}
	}
	return page, nil
}

func pageLines(lines []string, from, to, limit int) (resultPage, []string, error) {
	page, err := pageOf(len(lines), from, to, limit, func(item int) int { return jsonSize(lines[item-1]) })
	if err != nil {
		return page, nil, err
	}
	return page, lines[page.from-1 : page.to], nil
}

// describe adds the page position and how to continue to a tool result.
func (page resultPage) describe(result map[string]any) map[string]any {
	result["from"], result["to"], result["total"] = page.from, page.to, page.total
	if page.to < page.last {
		next := map[string]any{"from": page.to + 1}
		if page.last < page.total {
			next["to"] = page.last
		}
		result["next"] = next
	}
	return result
}

// jsonSize is the serialized size of one list item with its separator.
func jsonSize(value any) int {
	body, _ := json.Marshal(value)
	return len(body) + 1
}

// FitResult reports how many leading items one tool result shows whole beside
// text that already takes used bytes. A lone item is always shown.
func FitResult(used int, items []string) int {
	page, _ := pageOf(len(items), 0, 0, pageContentLimit-used, func(item int) int { return jsonSize(items[item-1]) })
	return page.to
}
