package cli

import (
	"bytes"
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
	streams := workflowReviewOutput(IO{Application: testDependencies(), Services: testExecutionServices(), Stderr: reviewConfirmationWriter(func(body []byte) (int, error) {
		if failing {
			return len(body) - 1, io.ErrShortWrite
		}
		return out.Write(body)
	})})
	if err := streams.reviewOutput(text); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("short output did not retain its boundary", err)
	}
	failing = false
	for range 2 {
		streams = workflowReviewOutput(streams)
		if err := streams.reviewOutput(text); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != text+"\n" {
		t.Fatal("same consumer did not write exactly one complete original report")
	}
	run.Review.Actions[1].Candidates[0].Findings[0].Evidence.ActualError += "\nChanged current problem"
	changed, _ := workflowReviewDecisionText(run)
	if changed == text || !strings.Contains(changed, "Changed current problem") {
		t.Fatal("the current problem did not change the displayed report")
	}
	if err := streams.reviewOutput(changed); err != nil || out.String() != text+"\n"+changed+"\n" {
		t.Fatal("changed original body was skipped", err)
	}
	var restored bytes.Buffer
	if err := workflowReviewOutput(IO{Stderr: &restored}).reviewOutput(changed); err != nil || restored.String() != changed+"\n" {
		t.Fatal("a new consumer inherited an output claim", err)
	}
}

func TestReviewOutputSerializesConcurrentConsumers(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprint("retry=", retry), func(t *testing.T) {
			var out bytes.Buffer
			var writing atomic.Bool
			attempts := 0
			streams := workflowReviewOutput(IO{Application: testDependencies(), Services: testExecutionServices(), Stderr: reviewConfirmationWriter(func(body []byte) (int, error) {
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
				run.Review.Actions[1].Candidates[0].Findings[0].Evidence.ActualError = fmt.Sprint("Current concern ", report)
				text, _ := workflowReviewDecisionText(run)
				for range copies {
					wait.Add(1)
					go func() {
						defer wait.Done()
						childStreams := workflowReviewOutput(streams)
						errorsSeen <- childStreams.reviewOutput(text)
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
				concern := fmt.Sprint("Current concern ", report)
				run.Review.Actions[1].Candidates[0].Findings[0].Evidence.ActualError = concern
				text, _ := workflowReviewDecisionText(run)
				if !strings.Contains(text, concern) || strings.Count(out.String(), text+"\n") != 1 {
					t.Fatalf("report %d was omitted, duplicated or interleaved: %q", report, out.String())
				}
			}
		})
	}
}
