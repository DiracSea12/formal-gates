package facade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"sync"
	"time"

	"formal-gates/internal/host"
)

// selectionCatalogueTTL bounds how long a native catalogue read is reused
// in-process. Each read starts the platform's own process, which takes seconds,
// while the answer depends only on platform, model, native configuration and
// runtime target and not on the node being edited.
const selectionCatalogueTTL = 2 * time.Minute

var selectionCatalogueClock = time.Now

// selectionCatalogueReads is derived read-only data held in memory for the
// current process. It is never persisted and is not a source of truth: a
// failed read is not stored, an entry expires after selectionCatalogueTTL, and
// ExecutionSelectionInput.Refresh forces a new read.
var selectionCatalogueReads = newCatalogueReads()

type catalogueRead struct {
	catalogue host.SelectionCatalogue
	at        time.Time
}

type catalogueCall struct {
	done      chan struct{}
	model     string
	catalogue host.SelectionCatalogue
	err       error
}

type catalogueKey struct {
	context string
	model   string
}

type catalogueReads struct {
	mu       sync.Mutex
	entries  map[catalogueKey]catalogueRead
	inflight map[string]*catalogueCall
}

func newCatalogueReads() *catalogueReads {
	return &catalogueReads{entries: map[catalogueKey]catalogueRead{}, inflight: map[string]*catalogueCall{}}
}

// catalogueReadKey names every input that shapes the answer.
func catalogueReadKey(root, runtimeTarget string, native map[string]string, provider, model string) catalogueKey {
	keys := make([]string, 0, len(native))
	for key := range native {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	digest := sha256.New()
	for _, part := range []string{root, runtimeTarget, provider} {
		digest.Write([]byte(strconv.Itoa(len(part)) + ":" + part))
	}
	for _, key := range keys {
		digest.Write([]byte(strconv.Itoa(len(key)) + ":" + key + strconv.Itoa(len(native[key])) + ":" + native[key]))
	}
	return catalogueKey{context: provider + "/" + hex.EncodeToString(digest.Sum(nil)), model: model}
}

// catalogueReportsModel distinguishes known model metadata from an unreported
// effort list. Exact query answers remain reusable even when native metadata is nil.
func catalogueReportsModel(catalogue host.SelectionCatalogue, model string) bool {
	if model == "" {
		model = catalogue.Current.Model
		if model == "" {
			model = catalogue.Default.Model
		}
	}
	for _, option := range catalogue.Models {
		if option.Value == model {
			return option.Efforts != nil
		}
	}
	return false
}

// read shares complete native metadata across models. Incomplete answers keep
// their exact key; concurrent model queries wait for the platform answer before
// deciding whether the native adapter must supply more metadata.
func (c *catalogueReads) read(ctx context.Context, key catalogueKey, refresh bool, fetch func() (host.SelectionCatalogue, error)) (host.SelectionCatalogue, error) {
	for {
		if err := ctx.Err(); err != nil {
			return host.SelectionCatalogue{}, err
		}
		c.mu.Lock()
		if refresh {
			// Waiting for an existing call does not satisfy this refresh.
			for cached := range c.entries {
				if cached.context == key.context {
					delete(c.entries, cached)
				}
			}
		}
		if entry, ok := c.entries[key]; ok && selectionCatalogueClock().Sub(entry.at) < selectionCatalogueTTL {
			c.mu.Unlock()
			return cloneCatalogue(entry.catalogue), nil
		}
		for cached, entry := range c.entries {
			if cached.context == key.context && selectionCatalogueClock().Sub(entry.at) < selectionCatalogueTTL && catalogueReportsModel(entry.catalogue, key.model) {
				c.mu.Unlock()
				return cloneCatalogue(entry.catalogue), nil
			}
		}
		if call, ok := c.inflight[key.context]; ok {
			c.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return host.SelectionCatalogue{}, ctx.Err()
			}
			if err := ctx.Err(); err != nil {
				return host.SelectionCatalogue{}, err
			}
			if !refresh && call.err != nil && call.model == key.model {
				return host.SelectionCatalogue{}, call.err
			}
			continue
		}
		call := &catalogueCall{done: make(chan struct{}), model: key.model}
		c.inflight[key.context] = call
		c.mu.Unlock()

		completed := false
		defer func() {
			c.mu.Lock()
			delete(c.inflight, key.context)
			if completed && call.err == nil {
				now := selectionCatalogueClock()
				for name, entry := range c.entries {
					if now.Sub(entry.at) >= selectionCatalogueTTL {
						delete(c.entries, name)
					}
				}
				c.entries[key] = catalogueRead{catalogue: cloneCatalogue(call.catalogue), at: now}
			}
			c.mu.Unlock()
			close(call.done)
		}()
		call.catalogue, call.err = fetch()
		if err := ctx.Err(); err != nil {
			// Caller cancellation is local; waiters may acquire a fresh lookup.
			call.err = nil
			return host.SelectionCatalogue{}, err
		}
		completed = true
		return cloneCatalogue(call.catalogue), call.err
	}
}

func cloneCatalogue(in host.SelectionCatalogue) host.SelectionCatalogue {
	out := in
	out.Current = cloneModelSelection(in.Current)
	out.Default = cloneModelSelection(in.Default)
	out.Options = cloneSelectionOptions(in.Options)
	if in.Models != nil {
		out.Models = make([]host.ModelOption, len(in.Models))
		for i, model := range in.Models {
			model.Options = cloneSelectionOptions(model.Options)
			if model.Efforts != nil {
				model.Efforts = append([]string{}, model.Efforts...)
			}
			out.Models[i] = model
		}
	}
	return out
}

func cloneModelSelection(in host.ModelSelection) host.ModelSelection {
	if in.Options != nil {
		options := make(map[string]string, len(in.Options))
		for key, value := range in.Options {
			options[key] = value
		}
		in.Options = options
	}
	return in
}

func cloneSelectionOptions(in []host.SelectionOption) []host.SelectionOption {
	if in == nil {
		return nil
	}
	out := make([]host.SelectionOption, len(in))
	for i, option := range in {
		if option.Choices != nil {
			option.Choices = append([]host.SelectionOptionValue{}, option.Choices...)
		}
		if option.Min != nil {
			v := *option.Min
			option.Min = &v
		}
		if option.Max != nil {
			v := *option.Max
			option.Max = &v
		}
		out[i] = option
	}
	return out
}
