package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

type nativeInteractionDelivery struct {
	Payload   map[string]any `json:"payload,omitempty"`
	Error     string         `json:"error,omitempty"`
	Written   bool           `json:"written,omitempty"`
	Delivered bool           `json:"delivered,omitempty"`
}

// Hook processes retain their own stdin/stdout. The invocation's native client
// owns their held requests and records delivery only after the original stdout write.
func serveNativeInteractions(listener net.Listener, client *nativeClient, spec *nativeInteractionSpec, validate func(map[string]any) error) {
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go holdNativeInteractionConnection(connection, client, spec, validate)
		}
	}()
}

func holdNativeInteractionConnection(connection net.Conn, client *nativeClient, spec *nativeInteractionSpec, validate func(map[string]any) error) {
	defer connection.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-client.answerStop:
			connection.Close()
		case <-done:
		}
	}()
	decoder := json.NewDecoder(connection)
	decoder.UseNumber()
	var params map[string]any
	err := decoder.Decode(&params)
	if err == nil {
		err = validate(params)
	}
	var requestID string
	if err == nil {
		requestID, err = spec.requestID(params, nil)
	}
	if err != nil {
		_ = json.NewEncoder(connection).Encode(nativeInteractionDelivery{Error: err.Error()})
		return
	}
	receipt := make(chan error, 1)
	completed := make(chan struct{})
	send := func(payload map[string]any) (func(error), error) {
		// This deadline starts after the user answers; it never bounds their wait.
		if err := connection.SetDeadline(time.Now().Add(client.hooks.defaultTimeoutOr())); err != nil {
			return nil, err
		}
		if err := json.NewEncoder(connection).Encode(nativeInteractionDelivery{Payload: payload}); err != nil {
			return nil, err
		}
		finish := func(err error) {
			ack := nativeInteractionDelivery{Delivered: err == nil}
			if err != nil {
				ack.Error = err.Error()
			}
			_ = json.NewEncoder(connection).Encode(ack)
			close(completed)
		}
		return finish, <-receipt
	}
	err = client.holdInteractionWithReply(spec, map[string]any{"method": spec.method}, params, send)
	if err != nil {
		_ = json.NewEncoder(connection).Encode(nativeInteractionDelivery{Error: err.Error()})
		return
	}
	var delivered nativeInteractionDelivery
	err = decoder.Decode(&delivered)
	received := err == nil
	if err == nil && !delivered.Written {
		err = fmt.Errorf("original native hook did not write its response: %s", delivered.Error)
	}
	receipt <- err
	if received {
		<-completed
	}
	client.invalidatePendings(requestID)
}

func answerNativeInteraction(endpoint string, params map[string]any, write func(map[string]any) error) error {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil || host != "127.0.0.1" {
		return fmt.Errorf("NATIVE_INTERACTION_UNAVAILABLE: original invocation endpoint is required")
	}
	connection, err := net.DialTimeout("tcp", endpoint, (&nativeHooks{}).defaultTimeoutOr())
	if err != nil {
		return err
	}
	defer connection.Close()
	if err := json.NewEncoder(connection).Encode(params); err != nil {
		return err
	}
	var response nativeInteractionDelivery
	if err := json.NewDecoder(connection).Decode(&response); err != nil {
		return err
	}
	if response.Error != "" {
		return fmt.Errorf("NATIVE_INTERACTION_UNAVAILABLE: %s", response.Error)
	}
	if response.Payload == nil {
		return fmt.Errorf("NATIVE_INTERACTION_UNAVAILABLE: original response is missing")
	}
	err = write(response.Payload)
	receipt := nativeInteractionDelivery{Written: err == nil}
	if err != nil {
		receipt.Error = err.Error()
	}
	if sent := json.NewEncoder(connection).Encode(receipt); sent != nil {
		if err != nil {
			return err
		}
		return sent
	}
	// The host must not observe hook completion before the original owner
	// publishes the stdout receipt, including a genuine decline or cancel.
	var committed nativeInteractionDelivery
	if readErr := json.NewDecoder(connection).Decode(&committed); err == nil {
		switch {
		case readErr != nil:
			err = readErr
		case committed.Error != "":
			err = fmt.Errorf("NATIVE_INTERACTION_UNAVAILABLE: %s", committed.Error)
		case !committed.Delivered:
			err = fmt.Errorf("NATIVE_INTERACTION_UNAVAILABLE: original delivery receipt is missing")
		}
	}
	return err
}

func forwardNativeInteraction(endpoint string, input io.Reader, output io.Writer) error {
	var params map[string]any
	decoder := json.NewDecoder(input)
	decoder.UseNumber()
	if err := decoder.Decode(&params); err != nil {
		return err
	}
	return answerNativeInteraction(endpoint, params, func(payload map[string]any) error {
		return json.NewEncoder(output).Encode(payload)
	})
}
