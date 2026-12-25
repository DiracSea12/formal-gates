package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	proofcodec "formal-gates/internal/harness/proof"
)

func interruptionOnlyAnswer(value any) bool {
	answer := objectOrEmpty(value)
	reason, _ := answer["interruptionReason"].(string)
	return len(answer) == 1 && strings.TrimSpace(reason) != ""
}

func (t *nativeWorkspaceTools) observeSubmission(request json.RawMessage, result any) error {
	value, err := decodeNativeJSON(request)
	if err != nil {
		return err
	}
	arguments, _, submitted := nativeSemanticCall(value, result)
	if !submitted {
		return nil
	}
	body, err := json.Marshal(arguments)
	if err != nil {
		return err
	}
	for i := len(t.facts) - 1; i >= 0; i-- {
		fact := t.facts[i]
		if fact.Kind != "semantics" || fact.Job != t.directory || string(fact.Content) != string(body) {
			continue
		}
		source, err := t.submissionSource(i + 1)
		if err != nil {
			return err
		}
		return t.services.Observed(context.Background(), t.directory, source)
	}
	return fmt.Errorf("successful semantic call has no original submitted fact")
}

// A submission source binds one prefix of the original append-only tool facts.
// Later progress extends those facts without replacing an earlier result source.
func (t *nativeWorkspaceTools) submissionSource(count int) (string, error) {
	identity, err := NativeStartEvidence(t.provider, t.directory, t.services)
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	for _, fact := range t.facts[:count] {
		body, err := json.Marshal(fact)
		if err != nil {
			return "", err
		}
		digest.Write(append(body, '\n'))
	}
	toolContext := nativeToolContext{Action: t.action, Workspace: t.workspace, RequestDigest: t.requestDigest, FactCount: count, FactDigest: hex.EncodeToString(digest.Sum(nil))}
	contextBody, err := json.Marshal(toolContext)
	if err != nil {
		return "", err
	}
	contextValue, err := decodeNativeJSON(contextBody)
	if err != nil {
		return "", err
	}
	source := map[string]any{"source": "submission", "provider": t.provider, "identity": identity, "context": contextValue}
	key, err := proofcodec.CanonicalDigest(source)
	if err != nil {
		return "", err
	}
	path := filepath.Join(t.directory, "source-"+key+".json")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if !t.readOnly {
		source["effects"] = map[string]any{"paths": append([]string{}, t.facts[count-1].Paths...)}
	}
	body, err := proofcodec.CanonicalBody(source)
	if err != nil {
		return "", err
	}
	return path, atomicfile.Publish(path, body, 0600, false)
}

func nativeSubmissionEvidence(provider, directory string, source map[string]any, services ExecutionServices) (worker.ResultSource, error) {
	request, digest, err := services.nativeRequest(directory)
	if err != nil {
		return worker.ResultSource{}, err
	}
	identity, err := nativeStartFromRequest(provider, directory, request, services)
	if err != nil {
		return worker.ResultSource{}, err
	}
	if source["source"] != "submission" || source["provider"] != provider || source["identity"] != identity {
		return worker.ResultSource{}, fmt.Errorf("semantic submission differs from its original native identity")
	}
	var toolContext nativeToolContext
	if err := decodeValue(source["context"], &toolContext); err != nil {
		return worker.ResultSource{}, err
	}
	facts, err := nativeToolFactsAt(directory, toolContext, request, digest)
	if err != nil {
		return worker.ResultSource{}, err
	}
	if len(facts) == 0 {
		return worker.ResultSource{}, ErrSemanticSubmissionMissing
	}
	fact := facts[len(facts)-1]
	if fact.Kind != "semantics" || fact.Job != directory || fact.RequestDigest != toolContext.RequestDigest {
		return worker.ResultSource{}, fmt.Errorf("submission prefix does not end at its original semantic fact")
	}
	if err := verifySemanticCall(directory, fact.Content, fact.TurnID, services); err != nil {
		return worker.ResultSource{}, err
	}
	if err := verifyEditCheckFacts(facts); err != nil {
		return worker.ResultSource{}, err
	}
	return (nativeSubmission{facts: facts, index: len(facts) - 1}).result(identity)
}

// previousReview is the case review that this execution completed last, or nil.
func (t *nativeWorkspaceTools) previousReview() []byte {
	for _, fact := range slices.Backward(t.facts) {
		if fact.Kind == "review" && fact.Job == t.directory {
			return fact.Content
		}
	}
	return nil
}

// answer is the whole result that a submission gives.
func (s nativeSubmission) answer() []byte {
	if review := s.fact().Review; review != 0 {
		return s.facts[review-1].Content
	}
	return s.fact().Content
}

func (s nativeSubmission) result(identity string) (worker.ResultSource, error) {
	fact := s.fact()
	digest, err := semanticFactDigest(fact)
	return worker.ResultSource{Answer: s.answer(), Digest: digest, Identity: identity, SourceResult: fact.SourceResult, TurnID: fact.TurnID, LocationFacts: workerLocationFacts(s.facts[:s.index+1])}, err
}

func semanticFactDigest(fact nativeToolFact) (string, error) {
	body, err := json.Marshal(fact)
	return definition.Digest(body), err
}

func nativeSemanticCall(request, result any) (arguments any, session string, submitted bool) {
	params := getOf(request, "params")
	name, success := getOf(params, "name"), getOf(result, "isError") == false
	if getOf(request, "method") == "item/tool/call" {
		name, success = getOf(params, "tool"), getOf(result, "success") == true
	}
	if getOf(request, "method") == "workflow/worker" && getOf(params, "operation") == "submit" {
		name, success = nativeSemanticTool, getOf(result, "isError") == false
		session, _ = getOf(params, "session").(string)
	}
	return getOf(params, "arguments"), session, name == nativeSemanticTool && success
}

func nativeSemanticRejection(directory string, expected int, callKey func(any) string) (string, error) {
	refused := make(map[string]bool)
	var reason string
	err := forEachEventLine(filepath.Join(directory, worker.ToolCallsFile), func(_, line string) error {
		row, err := decodeUniqueKeys([]byte(line))
		if err != nil {
			return err
		}
		request, result := getOf(row, "request"), getOf(row, "result")
		params := getOf(request, "params")
		if getOf(request, "method") != "tools/call" || getOf(params, "name") != nativeSemanticTool {
			return nil
		}
		key := callKey(params)
		if key == "" {
			return nil
		}
		contract := getOf(result, "isError") == true && getOf(getOf(result, "structuredContent"), "requirementRejected") == true
		if prior, exists := refused[key]; exists {
			contract = contract && prior
		}
		refused[key] = contract
		if contract {
			for _, content := range listOf(getOf(result, "content")) {
				if getOf(content, "type") == "text" {
					reason = nativeSelectionString(getOf(content, "text"))
					break
				}
			}
		}
		return nil
	})
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil || len(refused) != expected {
		return "", err
	}
	for _, contract := range refused {
		if !contract {
			return "", nil
		}
	}
	return reason, nil
}
