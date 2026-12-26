package testkit

import (
	"strings"
	"sync"
	"testing"
	"time"
)

type OutputBuffer struct {
	sync.Mutex
	text strings.Builder
}

func (b *OutputBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.text.Write(p)
}

func (b *OutputBuffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.text.String()
}

func WaitOutput(t *testing.T, out *OutputBuffer, token string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), token) {
		if time.Now().After(deadline) {
			t.Fatalf("missing %q in %s", token, out.String())
		}
		time.Sleep(time.Millisecond)
	}
}
