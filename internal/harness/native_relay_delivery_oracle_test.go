package harness

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeRelayDoesNotAskAgainDuringAnswerDelivery(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	_, candidate := f.prepare(1, 1, 1)
	if err := submitNativeAnswer(candidate, "original-host"); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	delivered := make(chan bool, 1)
	f.client.stdin = immediateReplyWriter{write: func(frame []byte) (int, error) {
		close(entered)
		<-release
		return f.sent.Write(frame)
	}}
	go func() { delivered <- f.client.deliverOneAnswer() }()
	<-entered
	var calls atomic.Int32
	type result struct {
		changed bool
		err     error
	}
	finished := make(chan result, 1)
	go func() {
		changed, err := RelayNativeInteractions(f.run, "same-original-host", func(any) error {
			calls.Add(1)
			return errors.New("a decided request was shown to the host again")
		}, nil, nil)
		finished <- result{changed, err}
	}()
	var got result
	returned := false
	select {
	case got = <-finished:
		returned = true
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if !<-delivered {
		t.Fatal("original answer did not finish delivery")
	}
	if !returned {
		select {
		case got = <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("relay did not finish after the original delivery")
		}
	}
	if calls.Load() != 0 || got.changed || got.err != nil {
		t.Fatalf("decided request was presented again: calls=%d changed=%v error=%v", calls.Load(), got.changed, got.err)
	}
	requireAnswerReceipt(t, candidate, "delivered")
}
