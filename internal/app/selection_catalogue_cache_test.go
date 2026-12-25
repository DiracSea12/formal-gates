package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

type catalogueRecorder struct {
	mu    sync.Mutex
	reads []string
}

func (r *catalogueRecorder) record(model string, native map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads = append(r.reads, model+"|"+native["claudeExecutable"])
}

func (r *catalogueRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reads)
}

// countedSelectionPlatform registers a selection platform whose catalogue lists
// two models with different effort lists and records each native read.
func countedSelectionPlatform(t *testing.T, suffix string) (*executionSelectionPlatform, *catalogueRecorder) {
	t.Helper()
	platform := selectionPlatformFixture(t, suffix, false)
	recorder := &catalogueRecorder{}
	platform.options = func(_, _ string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		recorder.record(model, native)
		return host.SelectionCatalogue{
			Source:  "counted " + native["claudeExecutable"],
			Models:  []host.ModelOption{{Value: "opaque-fast", Efforts: []string{"low", "high"}}, {Value: "opaque-careful", Efforts: []string{"medium"}}},
			Current: host.ModelSelection{Model: "opaque-fast"},
		}, nil
	}
	return platform, recorder
}

func queryNode(t *testing.T, root string, native map[string]string, platform, node, model string, refresh bool) ExecutionOptions {
	t.Helper()
	options, err := QueryExecutionOptions(t.Context(), root, "", "", native, workflow.ExecutionChoice{Provider: platform}, ExecutionSelectionInput{Node: node, Platform: platform, Model: model, Refresh: refresh})
	if err != nil {
		t.Fatalf("query %s/%s: %v", platform, node, err)
	}
	return options
}

func TestCatalogueKeepsLauncherAndPackageContext(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "runtime-context")
	root := t.TempDir()
	for _, runtime := range [][2]string{{"launcher-a", "package-a"}, {"launcher-a", "package-a"}, {"launcher-b", "package-a"}, {"launcher-b", "package-b"}} {
		_, err := QueryExecutionOptions(t.Context(), root, runtime[0], runtime[1], nil, workflow.ExecutionChoice{Provider: platform.descriptor.ID}, ExecutionSelectionInput{Node: "development"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(recorder.snapshot()); got != 3 {
		t.Fatalf("different admitted program/package reused a catalogue: %d reads", got)
	}
}

func TestExecutionOptionsShareOneNativeCatalogueReadAcrossNodes(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "shared")
	id, root := platform.descriptor.ID, t.TempDir()
	native := map[string]string{"claudeExecutable": "/bin/a"}
	var effective []string
	for _, node := range []string{"product-review", "development", "qa-blackbox", "development"} {
		options := queryNode(t, root, native, id, node, "", false)
		if options.Node.ID != node || options.Platform != id || len(options.Catalogue.Models) != 2 {
			t.Fatalf("node %s options = %+v", node, options)
		}
		effective = append(effective, options.Node.ID)
	}
	if !slices.Equal(effective, []string{"product-review", "development", "qa-blackbox", "development"}) {
		t.Fatalf("each node keeps its own identity: %v", effective)
	}
	if got := recorder.snapshot(); !slices.Equal(got, []string{"|/bin/a"}) {
		t.Fatalf("native reads = %v, want one read of platform %s without a model", got, id)
	}
}

func TestExecutionOptionsShareCompleteModelsWithinPlatformAndNativeContext(t *testing.T) {
	first, firstReads := countedSelectionPlatform(t, "first")
	second, secondReads := countedSelectionPlatform(t, "second")
	root := t.TempDir()
	nativeA, nativeB := map[string]string{"claudeExecutable": "/bin/a"}, map[string]string{"claudeExecutable": "/bin/b"}

	queryNode(t, root, nativeA, first.descriptor.ID, "development", "", false)
	careful := queryNode(t, root, nativeA, first.descriptor.ID, "development", "opaque-careful", false)
	if careful.Catalogue.Source != "counted /bin/a" {
		t.Fatalf("careful catalogue = %+v", careful.Catalogue)
	}
	queryNode(t, root, nativeB, first.descriptor.ID, "development", "", false)
	queryNode(t, root, nativeA, second.descriptor.ID, "development", "", false)
	queryNode(t, t.TempDir(), nativeA, first.descriptor.ID, "development", "", false)

	if got, want := firstReads.snapshot(), []string{"|/bin/a", "|/bin/b", "|/bin/a"}; !slices.Equal(got, want) {
		t.Fatalf("first platform reads = %v, want %v", got, want)
	}
	if got := secondReads.snapshot(); !slices.Equal(got, []string{"|/bin/a"}) {
		t.Fatalf("second platform reads = %v", got)
	}
	// The same keys again are all served without another native read.
	queryNode(t, root, nativeA, first.descriptor.ID, "product-review", "opaque-careful", false)
	queryNode(t, root, nativeB, first.descriptor.ID, "product-review", "", false)
	if got := len(firstReads.snapshot()); got != 3 {
		t.Fatalf("repeat reads hit the native platform again: %d reads", got)
	}
}

func TestExecutionOptionsDoNotCacheFailedNativeReads(t *testing.T) {
	platform := selectionPlatformFixture(t, "failing", false)
	var mu sync.Mutex
	calls := 0
	platform.options = func(string, string, map[string]string, string) (host.SelectionCatalogue, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return host.SelectionCatalogue{}, fmt.Errorf("native process unavailable")
		}
		return host.SelectionCatalogue{Models: []host.ModelOption{{Value: "opaque-fast"}}}, nil
	}
	id, root := platform.descriptor.ID, t.TempDir()
	if _, err := QueryExecutionOptions(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: id}, ExecutionSelectionInput{Node: "development"}); err == nil {
		t.Fatal("first native failure was swallowed")
	}
	queryNode(t, root, nil, id, "development", "", false)
	queryNode(t, root, nil, id, "qa-blackbox", "", false)
	if calls != 2 {
		t.Fatalf("native reads = %d, want failure then one success", calls)
	}
}

func TestExecutionOptionsReadNativeCatalogueAgainAfterExpiryOrRefresh(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "expiry")
	id, root := platform.descriptor.ID, t.TempDir()

	queryNode(t, root, nil, id, "development", "", false)
	queryNode(t, root, nil, id, "development", "", false)
	if got := len(recorder.snapshot()); got != 1 {
		t.Fatalf("reads before expiry = %d", got)
	}
	selectionCatalogueReads.mu.Lock()
	for key, entry := range selectionCatalogueReads.entries {
		entry.at = entry.at.Add(-selectionCatalogueTTL)
		selectionCatalogueReads.entries[key] = entry
	}
	selectionCatalogueReads.mu.Unlock()
	queryNode(t, root, nil, id, "development", "", false)
	if got := len(recorder.snapshot()); got != 2 {
		t.Fatalf("reads after expiry = %d", got)
	}
	queryNode(t, root, nil, id, "development", "", true)
	if got := len(recorder.snapshot()); got != 3 {
		t.Fatalf("reads after explicit refresh = %d", got)
	}
	queryNode(t, root, nil, id, "development", "", false)
	if got := len(recorder.snapshot()); got != 3 {
		t.Fatalf("refresh result was not reused: %d reads", got)
	}
}

func TestExecutionOptionsConcurrentSameKeyReadsNativeCatalogueOnce(t *testing.T) {
	platform := selectionPlatformFixture(t, "concurrent", false)
	started, release := make(chan struct{}, 32), make(chan struct{})
	var mu sync.Mutex
	calls := 0
	platform.options = func(string, string, map[string]string, string) (host.SelectionCatalogue, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		started <- struct{}{}
		<-release
		return host.SelectionCatalogue{Models: []host.ModelOption{{Value: "opaque-fast"}}}, nil
	}
	id, root := platform.descriptor.ID, t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			options, err := QueryExecutionOptions(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: id}, ExecutionSelectionInput{Node: "development"})
			if err == nil && len(options.Catalogue.Models) != 1 {
				err = fmt.Errorf("catalogue = %+v", options.Catalogue)
			}
			errs <- err
		}()
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no native read started")
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("concurrent native reads = %d, want 1", calls)
	}
}

func TestExecutionOptionsCallerEditsDoNotChangeLaterReads(t *testing.T) {
	platform, _ := countedSelectionPlatform(t, "mutation")
	id, root := platform.descriptor.ID, t.TempDir()
	first := queryNode(t, root, nil, id, "development", "", false)
	first.Catalogue.Models[0].Efforts[0] = "tampered"
	first.Catalogue.Models = first.Catalogue.Models[:1]
	again := queryNode(t, root, nil, id, "development", "", false)
	if len(again.Catalogue.Models) != 2 || again.Catalogue.Models[0].Efforts[0] != "low" {
		t.Fatalf("cached catalogue was changed through a returned copy: %+v", again.Catalogue)
	}
}

func TestExecutionOptionsReuseCompleteMetadataForSelectionAndRefresh(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "complete")
	original := platform.options
	platform.options = func(root, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		catalogue, err := original(root, target, native, model)
		catalogue.Default = host.ModelSelection{Model: "opaque-fast", Effort: "low"}
		catalogue.Options = []host.SelectionOption{{ID: "window", Kind: "integer", Current: "100"}}
		catalogue.Models[1].Options = []host.SelectionOption{{ID: "speed", Kind: "select", Choices: []host.SelectionOptionValue{{Value: "native-fast"}}}}
		return catalogue, err
	}
	root, id := t.TempDir(), platform.descriptor.ID
	first := queryNode(t, root, nil, id, "product-review", "", false)
	for _, model := range []string{"opaque-fast", "opaque-careful"} {
		answer := queryNode(t, root, nil, id, "development", model, false)
		if !reflect.DeepEqual(answer.Catalogue, first.Catalogue) {
			t.Fatalf("complete native metadata changed for %s: %+v", model, answer.Catalogue)
		}
	}
	selected, err := PrepareExecutionSelection(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: id}, ExecutionSelectionInput{Node: "gate", Model: "opaque-careful", Effort: "medium", Options: map[string]string{"speed": "native-fast", "window": "200"}})
	if err != nil || selected.Choice.Model != "opaque-careful" || selected.Choice.Options["speed"] != "native-fast" {
		t.Fatalf("native model options lost: %+v %v", selected, err)
	}
	if len(recorder.snapshot()) != 1 {
		t.Fatalf("complete directory reread across models/selection: %v", recorder.snapshot())
	}
	queryNode(t, root, nil, id, "gate", "opaque-careful", true)
	queryNode(t, root, nil, id, "repair", "opaque-fast", false)
	if len(recorder.snapshot()) != 2 {
		t.Fatalf("one explicit refresh reread the complete directory: %v", recorder.snapshot())
	}
}

func TestExecutionOptionsSupplementOnlyUnreportedModelMetadata(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "partial")
	platform.options = func(_, _ string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		recorder.record(model, native)
		catalogue := host.SelectionCatalogue{Current: host.ModelSelection{Model: "opaque-fast"}, Models: []host.ModelOption{{Value: "opaque-fast", Efforts: []string{"low"}}, {Value: "opaque-careful"}, {Value: "unreported"}, {Value: "unsupported", Efforts: []string{}}}}
		if model == "opaque-careful" {
			catalogue.Models[1].Efforts = []string{"medium"}
			catalogue.Models[1].Options = []host.SelectionOption{{ID: "native-option", Kind: "text"}}
		}
		return catalogue, nil
	}
	root, id := t.TempDir(), platform.descriptor.ID
	for _, model := range []string{"", "opaque-fast", "opaque-careful", "unreported", "opaque-careful", "unsupported", "unreported"} {
		queryNode(t, root, nil, id, "development", model, false)
	}
	if got := recorder.snapshot(); !slices.Equal(got, []string{"|", "opaque-careful|", "unreported|"}) {
		t.Fatalf("partial native metadata reads: %v", got)
	}
}

func TestExecutionOptionsConcurrentModelsShareCompleteNativeRead(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "models")
	original := platform.options
	started, release := make(chan struct{}, 2), make(chan struct{})
	platform.options = func(root, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		started <- struct{}{}
		<-release
		return original(root, target, native, model)
	}
	root, id := t.TempDir(), platform.descriptor.ID
	errs := make(chan error, 2)
	query := func(model string) {
		_, err := QueryExecutionOptions(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: id}, ExecutionSelectionInput{Node: "development", Model: model})
		errs <- err
	}
	go query("opaque-fast")
	<-started
	go query("opaque-careful")
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if len(recorder.snapshot()) != 1 {
		t.Fatalf("concurrent complete model reads: %v", recorder.snapshot())
	}
}

func TestCatalogueFailuresRetainRequestedModelIdentity(t *testing.T) {
	for _, requested := range []string{"a", "b"} {
		t.Run(requested, func(t *testing.T) {
			cache := newCatalogueReads()
			key := func(model string) catalogueKey {
				return catalogueReadKey("root", "launcher", "target", nil, "platform", model)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			ownerDone := make(chan error, 1)
			failure := errors.New("model a metadata unavailable")
			go func() {
				_, err := cache.read(context.Background(), key("a"), false, func() (host.SelectionCatalogue, error) {
					close(entered)
					<-release
					return host.SelectionCatalogue{}, failure
				})
				ownerDone <- err
			}()
			<-entered
			type answer struct {
				catalogue host.SelectionCatalogue
				err       error
			}
			waiterDone := make(chan answer, 1)
			var reads atomic.Int32
			complete := host.SelectionCatalogue{Current: host.ModelSelection{Model: "b"}, Models: []host.ModelOption{{Value: "a", Efforts: []string{"low"}}, {Value: "b", Efforts: []string{"high"}}}, Options: []host.SelectionOption{{ID: "window", Kind: "integer", Current: "100"}}}
			fetch := func() (host.SelectionCatalogue, error) { reads.Add(1); return complete, nil }
			go func() {
				cat, err := cache.read(context.Background(), key(requested), false, fetch)
				waiterDone <- answer{cat, err}
			}()
			select {
			case got := <-waiterDone:
				t.Fatalf("platform request did not wait for its current owner: %+v", got)
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			if err := <-ownerDone; !errors.Is(err, failure) {
				t.Fatalf("original model failure changed: %v", err)
			}
			got := <-waiterDone
			if requested == "a" {
				if !errors.Is(got.err, failure) || reads.Load() != 0 {
					t.Fatalf("same query did not share its original failure: %+v reads=%d", got, reads.Load())
				}
				if _, err := cache.read(context.Background(), key("b"), false, fetch); err != nil {
					t.Fatal(err)
				}
			} else if got.err != nil || reads.Load() != 1 || !reflect.DeepEqual(got.catalogue, complete) {
				t.Fatalf("another model inherited the failure or lost its answer: %+v reads=%d", got, reads.Load())
			}
			for _, model := range []string{"a", "b", ""} {
				cat, err := cache.read(context.Background(), key(model), false, func() (host.SelectionCatalogue, error) {
					t.Fatal("successful complete metadata was read again")
					return host.SelectionCatalogue{}, nil
				})
				if err != nil || !reflect.DeepEqual(cat, complete) {
					t.Fatalf("complete native metadata was not reused after failure: %+v %v", cat, err)
				}
			}
			if reads.Load() != 1 {
				t.Fatalf("successful supplemental reads = %d, want 1", reads.Load())
			}
		})
	}
}

func TestCatalogueWaitingReadHonorsCancellation(t *testing.T) {
	cache := newCatalogueReads()
	key := catalogueReadKey(t.TempDir(), "launcher", "runtime", nil, "platform", "")
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = cache.read(context.Background(), key, false, func() (host.SelectionCatalogue, error) {
			close(started)
			<-release
			return host.SelectionCatalogue{}, nil
		})
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := cache.read(ctx, key, true, func() (host.SelectionCatalogue, error) {
			t.Error("waiting caller started another fetch")
			return host.SelectionCatalogue{}, nil
		})
		waiter <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter remained blocked behind catalogue read")
	}
	close(release)
	<-finished
	if _, err := cache.read(context.Background(), key, false, func() (host.SelectionCatalogue, error) {
		t.Fatal("cancelled refresh discarded the completed original read")
		return host.SelectionCatalogue{}, nil
	}); err != nil {
		t.Fatal("cancelled refresh changed the original read", err)
	}
}

type catalogueWaitObserver struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *catalogueWaitObserver) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCatalogueReadContinuesAfterOwnerContextEnds(t *testing.T) {
	for _, end := range []string{"cancel", "deadline"} {
		t.Run(end, func(t *testing.T) {
			cache := newCatalogueReads()
			key := catalogueReadKey(t.TempDir(), "launcher", "runtime", nil, "platform", "")
			var ownerCtx context.Context
			var cancel context.CancelFunc
			wantOwnerError := context.Canceled
			if end == "deadline" {
				ownerCtx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
				wantOwnerError = context.DeadlineExceeded
			} else {
				ownerCtx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			started := make(chan struct{})
			ownerDone := make(chan error, 1)
			go func() {
				_, err := cache.read(ownerCtx, key, true, func() (host.SelectionCatalogue, error) {
					close(started)
					<-ownerCtx.Done()
					return host.SelectionCatalogue{}, fmt.Errorf("native selection interrupted: %w", ownerCtx.Err())
				})
				ownerDone <- err
			}()
			<-started
			waiterCtx := &catalogueWaitObserver{Context: context.Background(), waiting: make(chan struct{})}
			type answer struct {
				catalogue host.SelectionCatalogue
				err       error
			}
			want := host.SelectionCatalogue{Current: host.ModelSelection{Model: "native-model"}, Models: []host.ModelOption{{Value: "native-model", Efforts: []string{}}}}
			waiterDone := make(chan answer, 1)
			var reads atomic.Int32
			go func() {
				catalogue, err := cache.read(waiterCtx, key, true, func() (host.SelectionCatalogue, error) {
					reads.Add(1)
					return want, nil
				})
				waiterDone <- answer{catalogue, err}
			}()
			<-waiterCtx.waiting
			if end == "cancel" {
				cancel()
			}
			select {
			case err := <-ownerDone:
				if !errors.Is(err, wantOwnerError) {
					t.Fatal("owner context result changed", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("owner did not return after its context ended")
			}
			select {
			case got := <-waiterDone:
				if got.err != nil || reads.Load() != 1 || !reflect.DeepEqual(got.catalogue, want) {
					t.Fatalf("live waiter inherited owner cancellation: %+v reads=%d", got, reads.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("live waiter remained blocked after owner ended")
			}
			cached, err := cache.read(context.Background(), key, false, func() (host.SelectionCatalogue, error) {
				t.Fatal("successful replacement lookup was not cached")
				return host.SelectionCatalogue{}, nil
			})
			if err != nil || !reflect.DeepEqual(cached, want) {
				t.Fatal("replacement metadata changed", cached, err)
			}
		})
	}
}

func TestCatalogueNativeContextFailureRemainsShared(t *testing.T) {
	cache := newCatalogueReads()
	key := catalogueReadKey(t.TempDir(), "launcher", "runtime", nil, "platform", "")
	started, release := make(chan struct{}), make(chan struct{})
	ownerDone := make(chan error, 1)
	failure := fmt.Errorf("native operation timeout: %w", context.DeadlineExceeded)
	go func() {
		_, err := cache.read(context.Background(), key, false, func() (host.SelectionCatalogue, error) {
			close(started)
			<-release
			return host.SelectionCatalogue{}, failure
		})
		ownerDone <- err
	}()
	<-started
	waiterCtx := &catalogueWaitObserver{Context: context.Background(), waiting: make(chan struct{})}
	waiterDone := make(chan error, 1)
	var reads atomic.Int32
	go func() {
		_, err := cache.read(waiterCtx, key, false, func() (host.SelectionCatalogue, error) {
			reads.Add(1)
			return host.SelectionCatalogue{}, nil
		})
		waiterDone <- err
	}()
	<-waiterCtx.waiting
	close(release)
	if err := <-ownerDone; !errors.Is(err, failure) {
		t.Fatal("native failure changed for owner", err)
	}
	select {
	case err := <-waiterDone:
		if !errors.Is(err, failure) || reads.Load() != 0 {
			t.Fatal("native failure was retried or changed for same-model waiter", err, reads.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not receive the native failure")
	}
}

func TestCatalogueRefreshReadsCurrentSourceAfterInflightRead(t *testing.T) {
	platform := selectionPlatformFixture(t, "current-native-source", false)
	started, release := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	var changed atomic.Bool
	failure := errors.New("current native source unavailable")
	platform.options = func(string, string, map[string]string, string) (host.SelectionCatalogue, error) {
		n := reads.Add(1)
		capturedChanged := changed.Load()
		if n == 1 {
			close(started)
			<-release
		}
		if capturedChanged {
			return host.SelectionCatalogue{}, failure
		}
		return host.SelectionCatalogue{Source: "source before refresh", Models: []host.ModelOption{{Value: "native-model", Efforts: []string{}}}}, nil
	}
	root, id := t.TempDir(), platform.descriptor.ID
	firstDone := make(chan error, 1)
	go func() {
		_, err := QueryExecutionOptions(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: id}, ExecutionSelectionInput{Node: "development"})
		firstDone <- err
	}()
	<-started
	changed.Store(true)
	ctx := &catalogueWaitObserver{Context: context.Background(), waiting: make(chan struct{})}
	refreshed := make(chan error, 1)
	go func() { refreshed <- RefreshExecutionCatalogue(ctx, root, "", "", nil, id, "") }()
	<-ctx.waiting
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-refreshed; !errors.Is(err, failure) || reads.Load() != 2 {
		t.Fatalf("refresh did not validate the current native source: error=%v reads=%d", err, reads.Load())
	}
}

func TestCatalogueRefreshReplacesInflightSuccessOrFailure(t *testing.T) {
	for _, priorFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(priorFailure), func(t *testing.T) {
			cache := newCatalogueReads()
			key := func(model string) catalogueKey {
				return catalogueReadKey(t.Name(), "launcher", "runtime", nil, "platform", model)
			}
			started, release := make(chan struct{}), make(chan struct{})
			ownerDone := make(chan error, 1)
			failure := errors.New("previous native read failed")
			go func() {
				_, err := cache.read(context.Background(), key("a"), false, func() (host.SelectionCatalogue, error) {
					close(started)
					<-release
					if priorFailure {
						return host.SelectionCatalogue{}, failure
					}
					return host.SelectionCatalogue{Source: "previous"}, nil
				})
				ownerDone <- err
			}()
			<-started
			ctx := &catalogueWaitObserver{Context: context.Background(), waiting: make(chan struct{})}
			want := host.SelectionCatalogue{Source: "current", Current: host.ModelSelection{Model: "a"}, Models: []host.ModelOption{{Value: "a", Efforts: []string{"low"}}, {Value: "b", Efforts: []string{"high"}}}}
			var reads atomic.Int32
			refreshed := make(chan error, 1)
			go func() {
				got, err := cache.read(ctx, key("a"), true, func() (host.SelectionCatalogue, error) {
					reads.Add(1)
					return want, nil
				})
				if err == nil && !reflect.DeepEqual(got, want) {
					err = fmt.Errorf("refresh returned previous metadata: %+v", got)
				}
				refreshed <- err
			}()
			<-ctx.waiting
			close(release)
			if err := <-ownerDone; priorFailure != errors.Is(err, failure) || !priorFailure && err != nil {
				t.Fatal("original read outcome changed", err)
			}
			if err := <-refreshed; err != nil || reads.Load() != 1 {
				t.Fatal("refresh did not perform its own read", err, reads.Load())
			}
			for _, model := range []string{"a", "b", ""} {
				got, err := cache.read(context.Background(), key(model), false, func() (host.SelectionCatalogue, error) {
					t.Fatal("complete refreshed metadata was not shared")
					return host.SelectionCatalogue{}, nil
				})
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatal("refreshed model metadata changed", got, err)
				}
			}
		})
	}
}

// A platform whose catalogue read ignores the requested model answers every
// model with one native read, even when it reports no per-model efforts.
func TestExecutionOptionsModelIndependentPlatformReadsOnce(t *testing.T) {
	platform, recorder := countedSelectionPlatform(t, "unscoped")
	platform.descriptor.ModelScopedSelection = false
	platform.options = func(_, _ string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		recorder.record(model, native)
		return host.SelectionCatalogue{Models: []host.ModelOption{{Value: "opaque-fast"}, {Value: "opaque-careful"}}}, nil
	}
	root, id := t.TempDir(), platform.descriptor.ID
	for _, node := range []string{"development", "gate"} {
		for _, model := range []string{"", "opaque-fast", "opaque-careful"} {
			queryNode(t, root, nil, id, node, model, false)
		}
	}
	if got := recorder.snapshot(); !slices.Equal(got, []string{"|"}) {
		t.Fatalf("model-independent native reads: %v", got)
	}
}
