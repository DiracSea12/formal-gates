package cli

import (
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
)

// replyText is what the conversation reads from one tool result.
func replyText(t *testing.T, result map[string]any) string {
	t.Helper()
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatal("a tool result must carry one text", result)
	}
	return content[0].(map[string]any)["text"].(string)
}

// replyFacts is what a host program reads beside the text of the same result.
func replyFacts(t *testing.T, result map[string]any) (facts workflowHostFacts) {
	t.Helper()
	if err := json.Unmarshal(mustJSON(t, result["structuredContent"]), &facts); err != nil {
		t.Fatal("the host program lost its facts", result, err)
	}
	return facts
}

// workReply is one open work item as the conversation reads it.
type workReply struct{ kind, item, message, text string }

var workHeading = regexp.MustCompile(`(?s)工作项 ([A-Z]+)：(.*?)\nitem = (\S+)`)

func replyWork(text string) []workReply {
	headings := workHeading.FindAllStringSubmatchIndex(text, -1)
	var work []workReply
	for index, at := range headings {
		end := len(text)
		if index+1 < len(headings) {
			end = headings[index+1][0]
		}
		item := workReply{kind: text[at[2]:at[3]], message: text[at[4]:at[5]], item: text[at[6]:at[7]]}
		if body := text[at[1]:end]; item.kind == app.WorkShow {
			item.text = quotedText(body)
		} else {
			item.text = strings.TrimSpace(body)
		}
		work = append(work, item)
	}
	return work
}

// quotedText is the part of a reply the conversation sends the user verbatim.
func quotedText(text string) string {
	_, body, _ := strings.Cut(text, "----- 正文开始 -----\n")
	body, _, _ = strings.Cut(body, "\n----- 正文结束 -----")
	return body
}

var namedRun = regexp.MustCompile(`流程：(\S+)`)

// repliedRun is the run a reply reports on.
func repliedRun(t *testing.T, text string) string {
	t.Helper()
	name := namedRun.FindStringSubmatch(text)
	if name == nil {
		t.Fatal("the reply names no run", text)
	}
	return name[1]
}

var preparedPosition = regexp.MustCompile(`已准备好候选 (\d+)，尚未提交。`)

// preparedCandidate is the number a reply gives the change it prepared.
func preparedCandidate(t *testing.T, text string) int {
	t.Helper()
	number := preparedPosition.FindStringSubmatch(text)
	if number == nil {
		t.Fatal("the reply prepared no candidate", text)
	}
	position, err := strconv.Atoi(number[1])
	if err != nil {
		t.Fatal(err)
	}
	return position
}

func showTask(t *testing.T, text string) workReply {
	t.Helper()
	for _, item := range replyWork(text) {
		if item.kind == app.WorkShow {
			return item
		}
	}
	t.Fatal("未交付 SHOW", text)
	return workReply{}
}

// reopenDecisionReply answers the closed form a reply describes for owner.
func reopenDecisionReply(t *testing.T, text, owner string) map[string]string {
	t.Helper()
	for _, item := range replyWork(text) {
		id, _, err := app.WorkIdentity(item.item)
		if err != nil {
			t.Fatal(err)
		}
		if item.kind == app.WorkDecision && (owner == "" || owner == id) && strings.Contains(item.message, "reply.choice 选择 reopen") {
			return map[string]string{"item": item.item, "choice": "reopen"}
		}
	}
	t.Fatal("missing original dismissed question", owner, text)
	return nil
}

// recordedUserReplies are the user's saved answers to a run's forms, read with
// the acceptance its engine recorded.
func recordedUserReplies(t *testing.T, f *app.Application) []workflowUserReply {
	t.Helper()
	saved, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(f.Root(), f.RunID(), workflowRepliesPayload))
	if err != nil {
		t.Fatal(err)
	}
	var replies []workflowUserReply
	var requests []string
	for _, path := range saved {
		var reply workflowUserReply
		if err := readJSONFileInto(path, &reply); err != nil {
			t.Fatal(err)
		}
		replies, requests = append(replies, reply), append(requests, reply.RequestID)
	}
	resolved, err := f.ResolvedControls(requests)
	if err != nil {
		t.Fatal(err)
	}
	for index := range replies {
		if control, settled := resolved[replies[index].RequestID]; settled {
			replies[index].matchAcceptance(control)
		}
	}
	return replies
}

// acknowledgeShown takes back the user's own words a reply asked to show, as a
// drive reply does.
func acknowledgeShown(t *testing.T, f *app.Application, streams IO, text string) {
	t.Helper()
	for _, item := range replyWork(text) {
		if digest, reply := f.ReplyDeliveryDigest(item.item); reply {
			if err := acknowledgeWorkflowReply(streams, f, digest); err != nil {
				t.Fatal(err)
			}
		}
	}
}

var intakeNamed = regexp.MustCompile(`预检通过，已存为受理材料 (\d+)（intake）`)

// repliedIntake opens the intake a precheck reply names, as the next call
// selects it.
func repliedIntake(t *testing.T, root, text string) (app.IntakePreview, int) {
	t.Helper()
	named := intakeNamed.FindStringSubmatch(text)
	if named == nil {
		t.Fatal("precheck named no intake", text)
	}
	position, err := strconv.Atoi(named[1])
	if err != nil {
		t.Fatal(err)
	}
	path, selected, err := selectOriginalPayload(workflowPayloadDirectory(root, "", "intake"), position, io.Discard)
	if err != nil || !selected {
		t.Fatal("the named intake is not selectable", position, err)
	}
	return readIntake(t, root, path), position
}

func readIntake(t *testing.T, root, path string) app.IntakePreview {
	t.Helper()
	var receipt app.IntakeConfirmationReceipt
	if err := readJSONFileInto(path, &receipt); err != nil {
		t.Fatal(err)
	}
	preview, err := app.CheckIntakeCandidate(root, receipt, false)
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

var materialLine = regexp.MustCompile(`(?m)^(\d+)\. (.+)$`)

// repliedMaterials reads the numbered project files a reply lists.
func repliedMaterials(t *testing.T, text string) []requirementDocumentChoice {
	t.Helper()
	var materials []requirementDocumentChoice
	for _, line := range materialLine.FindAllStringSubmatch(text, -1) {
		position, err := strconv.Atoi(line[1])
		if err != nil {
			t.Fatal(err)
		}
		materials = append(materials, requirementDocumentChoice{Position: position, Path: line[2]})
	}
	slices.SortFunc(materials, func(a, b requirementDocumentChoice) int { return a.Position - b.Position })
	return materials
}

var offeredRun = regexp.MustCompile(`(?m)^\d+\. ([\w-]+)，`)

// offeredRuns lists the runs a reply offers, in the order they are numbered.
func offeredRuns(text string) []string {
	_, listed, _ := strings.Cut(text, "用 run 填写下面的序号选择一个：")
	listed, _, _ = strings.Cut(listed, "\n\n")
	var runs []string
	for _, line := range offeredRun.FindAllStringSubmatch(listed, -1) {
		runs = append(runs, line[1])
	}
	return runs
}
