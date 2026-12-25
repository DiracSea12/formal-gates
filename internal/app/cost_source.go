package app

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// executionSamples reads exact issued sources before a workflow transaction.
// Live observations and turn-scoped usage from a shared parent bind complete
// transcript records. Terminal worker usage and receipts bind the entire file.
func (f *Application) executionSamples(observed []workflow.ExecutionObservation, extraPaths ...string) (runstate.Observation, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return runstate.Observation{}, err
	}
	input := runstate.Observation{Costs: map[workflow.CostSourceRef]workflow.ResolvedCostSource{}}
	type sourceSample struct {
		path       string
		prefixSize int
	}
	var sources []sourceSample
	addSource := func(path string, size int, value string) {
		sources = append(sources, sourceSample{path, size})
		input.Facts.Facts = append(input.Facts.Facts, workflow.Fact{Source: workflow.SourceHost, Key: path, Value: value})
	}
	seen := map[string][]byte{}
	sample := func(path string, shared bool) ([]byte, error) {
		if body, ok := seen[path]; ok {
			return body, nil
		}
		body, value, err := readExecutionSource(path, 0)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		size := 0
		if shared {
			size = len(host.CompleteTranscriptPrefix(body))
			if size > 0 && size < len(body) {
				value = definition.Digest(body[:size])
			}
		}
		seen[path] = body
		addSource(path, size, value)
		return body, err
	}
	read := func(path string) ([]byte, error) { return sample(path, false) }
	readShared := func(path string) ([]byte, error) { return sample(path, true) }
	var measureParent func(directory, parent, requestDigest string) (host.Usage, error)
	if sampleParent := f.dependencies.ExecutionParentUsage; sampleParent != nil {
		measureParent = sampleParent(read, readShared)
	}
	for _, path := range extraPaths {
		if _, err := read(path); err != nil && !os.IsNotExist(err) {
			return input, err
		}
	}
	for _, attempt := range snapshot.State.Attempts {
		if attempt.Choice == nil {
			continue
		}
		for index, execution := range attempt.Executions {
			if execution.ClaimRevision == 0 {
				continue
			}
			ref := workflow.CostSourceRef{Execution: workflow.ExecutionRef{RunID: f.runID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}, RunID: f.runID, ActionID: attempt.ActionID, Provider: attempt.Choice.Provider, Correlation: execution.ID}
			resolved := workflow.ResolvedCostSource{State: workflow.CostSourceUnavailable, Reason: "original execution has no verified usage source"}
			observedEnd := execution.Observed
			indexOfEnd := slices.IndexFunc(observed, func(fact workflow.ExecutionObservation) bool {
				return fact.Ref == ref.Execution && fact.RequestDigest == execution.RequestDigest && fact.DispatchComplete()
			})
			if indexOfEnd >= 0 {
				observedEnd = &observed[indexOfEnd]
			} else if observedEnd.DispatchComplete() && snapshot.State.ExecutionCostSettled(execution.ID) {
				continue
			}
			if !observedEnd.DispatchComplete() {
				resolved.State = workflow.CostSourcePending
			} else if f.dependencies.NativeUsageSource != nil || observedEnd.StartBlocked() {
				var usage host.Usage
				request, readErr := read(filepath.Join(execution.Directory, "native-request.json"))
				var path string
				if readErr == nil {
					path, readErr = f.nativeUsageSource(snapshot.State, ref, execution.Directory, request, observedEnd)
				}
				if readErr == nil && !observedEnd.StartBlocked() {
					var body []byte
					body, readErr = read(path)
					if readErr == nil {
						var descriptor host.Descriptor
						descriptor, readErr = host.Lookup(ref.Provider)
						if readErr == nil && descriptor.ReadUsage != nil {
							prefix := host.CompleteTranscriptPrefix(body)
							var scoped bool
							if descriptor.ReadExecutionUsage != nil && execution.Parent == "" {
								scoped = execution.TurnRetry != nil
								if !scoped {
									scoped, readErr = sharedUsageTranscript(attempt.Executions[index:], request, read)
								}
							}
							if readErr == nil {
								if scoped {
									usage, readErr = descriptor.ReadExecutionUsage(execution.Directory, prefix, read)
								} else {
									usage, readErr = descriptor.ReadUsage(bytes.NewReader(prefix))
								}
							}
							if len(prefix) != len(body) {
								readErr = fmt.Errorf("original usage transcript has an unfinished final record")
							}
						} else if readErr == nil {
							readErr = fmt.Errorf("native usage parser is unavailable")
						}
					}
				}
				if execution.Parent != "" && !host.ControllerChild(snapshot.State.RunProvider, ref.Provider) {
					if measureParent != nil {
						parent, err := measureParent(execution.Directory, execution.Parent, execution.RequestDigest)
						usage.Add(parent)
						readErr = errors.Join(readErr, err)
					} else {
						readErr = errors.Join(readErr, errors.New("execution parent usage is unavailable"))
					}
				}
				resolved.Usage = workflow.TokenUsage(usage)
				if readErr == nil {
					resolved.State, resolved.Reason = workflow.CostSourceReady, ""
				} else {
					resolved.Reason = readErr.Error()
				}
			}
			input.Costs[ref] = resolved
		}
	}
	for _, fact := range observed {
		size, digest := fact.SourcePrefix()
		if size == 0 {
			continue
		}
		if body, exact := seen[fact.Source]; exact {
			if len(body) < size || definition.Digest(body[:size]) != digest {
				return input, fmt.Errorf("execution source %s differs from the observed transcript prefix", fact.Source)
			}
			continue
		}
		addSource(fact.Source, size, digest)
	}
	input.Read = func() (workflow.Facts, error) {
		facts := workflow.Facts{}
		for _, source := range sources {
			_, value, err := readExecutionSource(source.path, source.prefixSize)
			if err != nil && !os.IsNotExist(err) {
				return facts, fmt.Errorf("execution source %s: %w", source.path, err)
			}
			facts.Facts = append(facts.Facts, workflow.Fact{Source: workflow.SourceHost, Key: source.path, Value: value})
		}
		return facts, nil
	}
	return input, nil
}

func readExecutionSource(path string, prefixSize int) ([]byte, string, error) {
	file, err := atomicfile.OpenRead(path)
	if os.IsNotExist(err) {
		return nil, "MISSING", err
	}
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	var reader io.Reader = file
	if prefixSize != 0 {
		reader = io.LimitReader(file, int64(prefixSize))
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, "", err
	}
	if len(body) < prefixSize {
		return body, "TRUNCATED", nil
	}
	return body, definition.Digest(body), nil
}

// A signed continuation shares its transcript with the normally completed
// writer immediately before it. Rereading either execution keeps its own usage.
func sharedUsageTranscript(executions []workflow.Execution, body []byte, read func(string) ([]byte, error)) (bool, error) {
	request, err := decodeNativeRequest(body)
	if err != nil || len(request.fields["continuation"]) != 0 {
		return err == nil, err
	}
	if len(executions) < 2 || executions[1].ClaimRevision == 0 {
		return false, nil
	}
	next := executions[1]
	b, err := read(filepath.Join(next.Directory, "native-request.json"))
	if err != nil {
		return false, err
	}
	request, err = decodeNativeRequest(b)
	if err != nil {
		return false, err
	}
	if request.digest() != next.RequestDigest {
		return false, fmt.Errorf("execution usage successor differs from its signed request")
	}
	return len(request.fields["continuation"]) != 0, nil
}

func (f *Application) nativeUsageSource(state *workflow.State, ref workflow.CostSourceRef, directory string, body []byte, observedEnd *workflow.ExecutionObservation) (string, error) {
	request, err := decodeNativeRequest(body)
	if err != nil {
		return "", err
	}
	binding, err := request.binding(false)
	if err != nil {
		return "", err
	}
	if binding.Execution != ref.Execution || binding.RunID != ref.RunID {
		return "", fmt.Errorf("execution usage request differs from its issued reference")
	}
	handle, err := executionReference(state, ref.Execution, directory, request.digest())
	if err != nil {
		return "", err
	}
	if observedEnd != nil && observedEnd.StartBlocked() {
		if !handle.Empty() || host.ControllerChild(state.RunProvider, ref.Provider) {
			return "", fmt.Errorf("refused delivery has no distinct execution parent")
		}
		return "", nil
	}
	if observedEnd != nil && observedEnd.Reference.Provider == handle.Provider && bytes.Equal(observedEnd.Reference.Payload, handle.Payload) {
		path, reason := observedEnd.UsageSource()
		if reason != "" {
			return "", errors.New(reason)
		}
		if path != "" {
			return path, nil
		}
	}
	return f.dependencies.NativeUsageSource(installProvider(ref.Provider), directory, handle, body)
}

func mergeObservation(left, right runstate.Observation) runstate.Observation {
	result := left
	result.Facts.Facts = append(append([]workflow.Fact(nil), left.Facts.Facts...), right.Facts.Facts...)
	result.Read = func() (workflow.Facts, error) {
		facts := workflow.Facts{}
		for _, input := range []runstate.Observation{left, right} {
			if input.Read == nil {
				continue
			}
			part, err := input.Read()
			if err != nil {
				return facts, err
			}
			facts.Facts = append(facts.Facts, part.Facts...)
		}
		return facts, nil
	}
	return result
}
