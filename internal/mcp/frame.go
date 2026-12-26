package mcp

import (
	"encoding/json"
	"io"

	"formal-gates/internal/host"
)

// inboundFrame is one decoded inbound message on the transport.
type inboundFrame struct {
	Raw           json.RawMessage
	ID            json.RawMessage
	Method        string
	RequestID     json.RawMessage
	Result        json.RawMessage
	Error         json.RawMessage
	Params        json.RawMessage
	scope         string
	scopeResolved bool
	tool          *toolCallRequest
}

type toolCallRequest struct {
	Name             string          `json:"name"`
	Arguments        json.RawMessage `json:"arguments"`
	Metadata         json.RawMessage `json:"_meta"`
	progressToken    json.RawMessage
	relatedRequestID json.RawMessage
	controlRelation  nativeControlRelation
	nativeChildStart bool
	caller           host.Call
	operation        string
	err              error
	callerErr        error
}

func (frame *inboundFrame) readToolCall() *toolCallRequest {
	if frame.tool == nil {
		frame.tool = &toolCallRequest{}
		frame.tool.err = json.Unmarshal(frame.Params, frame.tool)
		if frame.tool.err == nil {
			var arguments struct {
				Operation string
				Source    json.RawMessage
			}
			if len(frame.tool.Arguments) != 0 {
				if json.Unmarshal(frame.tool.Arguments, &arguments) != nil {
					arguments.Operation, arguments.Source = "", nil
				}
			}
			frame.tool.operation = arguments.Operation
			source, err := host.DecodeCallSource(arguments.Source)
			if err == nil {
				frame.tool.caller, err = host.ReadCall(frame.tool.Metadata, source)
			}
			frame.tool.callerErr = err
			var metadata struct {
				ProgressToken    json.RawMessage `json:"progressToken"`
				RelatedRequestID json.RawMessage `json:"formal-gates/related-request-id"`
				NativeChildStart bool            `json:"formal-gates/native-child-start"`
			}
			_ = json.Unmarshal(frame.tool.Metadata, &metadata)
			frame.tool.progressToken = metadata.ProgressToken
			frame.tool.nativeChildStart = metadata.NativeChildStart
			if len(metadata.RelatedRequestID) != 0 && metadata.RelatedRequestID[0] == '{' {
				_ = json.Unmarshal(metadata.RelatedRequestID, &frame.tool.controlRelation)
			} else {
				frame.tool.relatedRequestID = metadata.RelatedRequestID
			}
		}
	}
	return frame.tool
}

// readFrames decodes the host's messages until EOF or a malformed frame.
func (s *server) readFrames(in io.Reader) {
	defer close(s.frames)
	decoder := json.NewDecoder(in)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if err != io.EOF {
				s.decodeDone <- err
			}
			return
		}
		var frame inboundFrame
		var decoded struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			s.decodeDone <- err
			return
		}
		frame.ID, frame.Method, frame.Params, frame.Result, frame.Error = decoded.ID, decoded.Method, decoded.Params, decoded.Result, decoded.Error
		if frame.Method == "tools/call" {
			frame.readToolCall()
		}
		if frame.Method == "notifications/cancelled" {
			var cancelled struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(frame.Params, &cancelled)
			frame.RequestID = cancelled.RequestID
		}
		frame.Raw = raw
		select {
		case s.frames <- frame:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *server) encode(value any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.encoder.Encode(value)
}

func (s *server) encodeBusy(id json.RawMessage, message string) error {
	return s.encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": message}})
}
