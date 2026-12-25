package cli

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
)

// Concurrent readers see complete original request bytes while the application
// publishes and claims the execution.
func TestInvocationFilePublishesCompleteRequest(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	directory := filepath.Join(root, app.EngineNamespace, "native-consumer")
	stop := make(chan struct{})
	var readers sync.WaitGroup
	var mu sync.Mutex
	var observed [][]byte
	read := func() {
		err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || entry.Name() != "native-request.json" {
				return nil
			}
			body, err := atomicfile.ReadFile(path)
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if !json.Valid(body) {
				t.Errorf("reader observed incomplete request: %q", body)
			}
			mu.Lock()
			observed = append(observed, body)
			mu.Unlock()
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					read()
					return
				default:
					read()
				}
			}
		}()
	}
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	close(stop)
	readers.Wait()
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	if len(observed) == 0 {
		t.Fatal("readers did not observe the published original request")
	}
	for _, body := range observed {
		if !bytes.Equal(body, op.Request) {
			t.Fatal("reader bytes differ from the signed original request")
		}
	}
}
