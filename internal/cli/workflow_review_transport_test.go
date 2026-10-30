package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestReviewOutputUsesCallerWriterAndRetainsFailedWrites(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	text, _ := workflowReviewDecisionText(run)
	var out bytes.Buffer
	failing := true
	streams := workflowReviewOutput(IO{Stderr: reviewConfirmationWriter(func(body []byte) (int, error) {
		if failing {
			return len(body) - 1, io.ErrShortWrite
		}
		return out.Write(body)
	})})
	if err := requireWorkflowReviewFeedback(streams, run); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("short output did not retain its boundary", err)
	}
	failing = false
	for range 2 {
		streams = workflowReviewOutput(streams)
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != text+"\n" {
		t.Fatal("same consumer did not write exactly one complete original report")
	}
	run.Review.Actions[1].Candidates[0].Findings[0].Evidence.Message += "\nChanged current problem"
	changed, _ := workflowReviewDecisionText(run)
	if err := requireWorkflowReviewFeedback(streams, run); err != nil || out.String() != text+"\n"+changed+"\n" {
		t.Fatal("changed original body was skipped", err)
	}
	var restored bytes.Buffer
	if err := requireWorkflowReviewFeedback(workflowReviewOutput(IO{Stderr: &restored}), run); err != nil || restored.String() != changed+"\n" {
		t.Fatal("a new consumer inherited an output claim", err)
	}
	for _, streams := range []IO{{Stderr: &out, nativeForm: func(any) error { return nil }}, {Stderr: &out, nativeConfirmation: func(context.Context) func(any) error { return nil }}} {
		before := out.String()
		var pending *workflowReviewFeedbackRequired
		if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &pending) || out.String() != before {
			t.Fatal("MCP internal diagnostics were accepted as conversation output", err)
		}
	}
}

func TestReviewFeedbackContinuationIsSharedAndDoesNotApprove(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	text := workflowReviewFeedback(run.Review)
	for _, source := range []*workflowNativeSource{nil, {Session: "claude-session"}, {Transport: "codex-code-mode"}} {
		forms := 0
		streams := IO{nativeSource: source, nativeForm: func(any) error { forms++; return nil }}
		var pending *workflowReviewFeedbackRequired
		if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &pending) || pending.feedback != text || forms != 0 {
			t.Fatal("original review was not returned before its native decision", err, forms)
		}
		for _, original := range workflowReviewFeedbackSources(run) {
			streams.presentation = append(streams.presentation, workflowPresentation{Source: original})
		}
		if err := requireWorkflowReviewFeedback(streams, run); err != nil || forms != 0 {
			t.Fatal("continuation depended on a host transcript or became an approval", err, forms)
		}
	}
}

func TestReviewOutputSerializesConcurrentConsumers(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprint("retry=", retry), func(t *testing.T) {
			var out bytes.Buffer
			var writing atomic.Bool
			attempts := 0
			streams := workflowReviewOutput(IO{Stderr: reviewConfirmationWriter(func(body []byte) (int, error) {
				if !writing.CompareAndSwap(false, true) {
					return 0, errors.New("concurrent writes reached the output")
				}
				defer writing.Store(false)
				runtime.Gosched()
				attempts++
				if retry {
					switch attempts {
					case 1:
						return len(body) - 1, io.ErrShortWrite
					case 2:
						return 0, io.ErrClosedPipe
					}
				}
				return out.Write(body)
			})})
			const reports, copies = 8, 16
			var wait sync.WaitGroup
			errorsSeen := make(chan error, reports*copies)
			for report := range reports {
				run := admittedReviewFeedbackFixture()
				run.Review.Actions[1].Candidates[0].Findings[0].Evidence.Message = fmt.Sprint("Current concern ", report)
				for range copies {
					wait.Add(1)
					go func() {
						defer wait.Done()
						childStreams := workflowReviewOutput(streams)
						errorsSeen <- requireWorkflowReviewFeedback(childStreams, run)
					}()
				}
			}
			wait.Wait()
			close(errorsSeen)
			shortWrites, failedWrites := 0, 0
			for err := range errorsSeen {
				switch {
				case err == nil:
				case errors.Is(err, io.ErrShortWrite):
					shortWrites++
				case errors.Is(err, io.ErrClosedPipe):
					failedWrites++
				default:
					t.Fatal(err)
				}
			}
			failures := 0
			if retry {
				failures = 1
			}
			if shortWrites != failures || failedWrites != failures || attempts != reports+2*failures {
				t.Fatalf("writes were lost or retried after success: attempts=%d short=%d failed=%d", attempts, shortWrites, failedWrites)
			}
			for report := range reports {
				run := admittedReviewFeedbackFixture()
				run.Review.Actions[1].Candidates[0].Findings[0].Evidence.Message = fmt.Sprint("Current concern ", report)
				text, _ := workflowReviewDecisionText(run)
				if strings.Count(out.String(), text+"\n") != 1 {
					t.Fatalf("report %d was omitted, duplicated or interleaved: %q", report, out.String())
				}
			}
		})
	}
}
