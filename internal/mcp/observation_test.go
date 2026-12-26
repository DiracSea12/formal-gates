package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
)

func TestServeConfigureBesidePendingConfirmation(t *testing.T) {
	f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		if name == "configure" {
			return "panel-opened", nil
		}
		form := &Form{Message: "original-confirmation", RequestedSchema: map[string]any{"type": "object"}}
		if err := confirm(form); err != nil {
			return nil, err
		}
		return "original-answer:" + string(form.Content), nil
	})
	f.send(`{"id":2,"method":"tools/call","params":{"name":"confirm_conversation","arguments":{"root":"project","run":1}}}`)
	testkit.WaitOutput(t, &f.out, `"message":"original-confirmation"`)
	f.send(`{"id":3,"method":"tools/call","params":{"name":"configure","arguments":{"root":"project","run":1}}}`)
	testkit.WaitOutput(t, &f.out, `"id":3,`)
	if !strings.Contains(f.out.String(), "panel-opened") {
		t.Fatalf("configuration was refused: %s", f.out.String())
	}
	if strings.Contains(f.out.String(), `"id":2,"jsonrpc":"2.0","result"`) {
		t.Fatal("configuration ended the original confirmation")
	}
	f.send(`{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"value":"own-answer"}}}`)
	testkit.WaitOutput(t, &f.out, "original-answer:")
	testkit.WaitOutput(t, &f.out, "own-answer")
}

func TestServeIndependentObservationTakeover(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) {
			started := make(chan int, 4)
			ended := make(chan int, 4)
			unwind := make(chan struct{})
			f := startServeFixture(t, func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
				var args struct {
					Run        int
					Generation int
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
				started <- args.Generation
				if args.Generation == 3 {
					return "replacement-observed", nil
				}
				<-ctx.Done()
				ended <- args.Generation
				if args.Generation == 2 {
					<-unwind
				}
				return nil, ctx.Err()
			})
			t.Cleanup(func() {
				select {
				case <-unwind:
				default:
					close(unwind)
				}
			})
			f.send(`{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":1,"generation":1},"_meta":{"threadId":"thread"}}}`)
			if got := <-started; got != 1 {
				t.Fatal(got)
			}
			f.send(`{"id":3,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":2,"generation":2},"_meta":{"threadId":"thread"}}}`)
			if got := <-started; got != 2 {
				t.Fatal(got)
			}
			f.send(`{"id":4,"method":"tools/call","params":{"name":"drive","arguments":{"root":"project","run":2,"generation":3},"_meta":{"threadId":"thread"}}}`)
			select {
			case got := <-ended:
				if got != 2 {
					t.Fatalf("another run cancelled: %d", got)
				}
			case got := <-started:
				t.Fatalf("replacement started before original observation ended: %d", got)
			case <-time.After(time.Second):
				t.Fatal("original independent observation was not taken over")
			}
			if cancelled {
				f.send(`{"method":"notifications/cancelled","params":{"requestId":4}}`)
			}
			f.send(`{"id":5,"method":"ping"}`)
			testkit.WaitOutput(t, &f.out, `"id":5,`)
			select {
			case got := <-started:
				t.Fatalf("replacement started before original observer unwound: %d", got)
			default:
			}
			close(unwind)
			testkit.WaitOutput(t, &f.out, `"id":3,"jsonrpc":"2.0","result"`)
			if cancelled {
				f.send(`{"id":6,"method":"ping"}`)
				testkit.WaitOutput(t, &f.out, `"id":6,`)
				select {
				case got := <-started:
					t.Fatalf("cancelled replacement started: %d", got)
				default:
				}
			} else {
				testkit.WaitOutput(t, &f.out, "replacement-observed")
				if got := <-started; got != 3 {
					t.Fatal(got)
				}
			}
			select {
			case got := <-ended:
				t.Fatalf("unrelated observer ended: %d", got)
			default:
			}
		})
	}
}

func TestServeBusyNamesStableIndependentCall(t *testing.T) {
	started := make(chan string)
	f := startServeFixture(t, func(ctx context.Context, name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		started <- name
		<-ctx.Done()
		return nil, ctx.Err()
	})
	for _, call := range []struct {
		id, name, arguments, metadata string
	}{
		{`"active"`, "drive", `{"root":"project","run":1}`, `{}`},
		{`"b"`, "confirm_control", `{"root":"project","run":2}`, `{}`},
		{`"a"`, "drive", `{"root":"project","run":3}`, `{}`},
		{`"0"`, "configure", `{}`, `{}`},
		{`"1"`, "worker", `{"material":"original-material","source":{"session":"parent","agent":"child"}}`, `{"claudecode/toolUseId":"toolu_claim"}`},
	} {
		f.send(fmt.Sprintf(`{"id":%s,"method":"tools/call","params":{"name":%q,"arguments":%s,"_meta":%s}}`, call.id, call.name, call.arguments, call.metadata))
		if got := <-started; got != call.name {
			t.Fatalf("started %s instead of %s", got, call.name)
		}
	}
	f.send(`{"method":"notifications/cancelled","params":{"requestId":"active"}}`)
	testkit.WaitOutput(t, &f.out, `"id":"active","jsonrpc":"2.0","result"`)
	for request := 10; request < 42; request++ {
		f.send(fmt.Sprintf(`{"id":%d,"method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`, request))
		testkit.WaitOutput(t, &f.out, fmt.Sprintf(`"id":%d,`, request))
		if !strings.Contains(f.out.String(), fmt.Sprintf(`"message":"the previous drive call is still waiting for its result; retry this request after it returns"},"id":%d,`, request)) {
			t.Fatalf("busy selected another independent call: %s", f.out.String())
		}
	}
	f.send(`{"method":"notifications/cancelled","params":{"requestId":"a"}}`)
	testkit.WaitOutput(t, &f.out, `"id":"a","jsonrpc":"2.0","result"`)
	f.send(`{"id":42,"method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`)
	testkit.WaitOutput(t, &f.out, `"id":42,`)
	if !strings.Contains(f.out.String(), `"message":"the previous confirm_control call is still waiting for its result; retry this request after it returns"},"id":42,`) {
		t.Fatalf("busy did not select the remaining workflow call: %s", f.out.String())
	}
	f.send(`{"method":"notifications/cancelled","params":{"requestId":"b"}}`)
	testkit.WaitOutput(t, &f.out, `"id":"b","jsonrpc":"2.0","result"`)
	f.send(`{"id":43,"method":"tools/call","params":{"name":"ordinary_control","arguments":{}}}`)
	if got := <-started; got != "ordinary_control" {
		t.Fatalf("slot-free calls held the ordinary slot: %s", got)
	}
}
