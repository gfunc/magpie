package tokengateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const maxStreamMessage = 64 << 20

var streamTerminals = map[Protocol]string{
	Chat:      "[DONE]",
	Responses: "response.completed",
	Messages:  "message_stop",
}

// SupportsStreaming reports whether the model protocol has a server stream RPC.
func (p Protocol) SupportsStreaming() bool {
	return streamTerminals[p] != ""
}

// ValidStreamKey reports whether a stream key survives both HTTP and gRPC unchanged.
func ValidStreamKey(key string) bool {
	return ValidKey(key) && !strings.Contains(key, ",") && strings.TrimSpace(key) == key
}

func validateStreamCall(call ModelCall, emit func(Frame) error) error {
	switch {
	case !call.Protocol.SupportsStreaming():
		return ErrStreamUnsupported
	case !validGroupID(call.ModelID) || strings.ContainsAny(call.ModelID, ":\\%"):
		return &Refusal{Status: http.StatusBadRequest, Reason: "REQUEST_INVALID", Message: "invalid public model id"}
	case !ValidStreamKey(call.Key):
		return &Refusal{Status: http.StatusBadRequest, Reason: "TOKEN_GATEWAY_IDEMPOTENCY_KEY_REQUIRED", Message: "invalid Idempotency-Key"}
	case emit == nil:
		return &Refusal{Status: http.StatusBadRequest, Reason: "REQUEST_INVALID", Message: "stream requires a frame receiver"}
	}
	return nil
}

type streamPhase uint8

const (
	streamWaiting streamPhase = iota
	streamStarted
	streamTerminal
)

func receiveFrames(ctx context.Context, protocol Protocol, next func() (Frame, error), emit func(Frame) error) error {
	phase := streamWaiting
	for ctx.Err() == nil {
		frame, err := next()
		if ctx.Err() != nil {
			break
		}
		if err == io.EOF && phase == streamTerminal {
			return nil
		}
		if err == nil && (len(frame.Data) == 0 || bytes.ContainsAny(frame.Data, "\r\n") || phase == streamTerminal && frame.Kind != FrameError) {
			err = invalidStream()
		}
		if err != nil {
			if phase != streamWaiting {
				return emit(interruptedStreamFrame(protocol))
			}
			if err == io.EOF {
				return invalidStream()
			}
			return err
		}
		if err := emit(frame); err != nil {
			return err
		}
		switch frame.Kind {
		case FrameDelta:
			phase = streamStarted
		case FrameTerminal:
			phase = streamTerminal
		case FrameError:
			return nil
		}
	}
	return ctx.Err()
}

func unavailable() *Refusal {
	return &Refusal{Status: http.StatusServiceUnavailable, Reason: "ENFORCEMENT_UNAVAILABLE", Message: "token gateway unavailable"}
}

func invalidStream() *Refusal {
	return &Refusal{Status: http.StatusBadGateway, Reason: "UPSTREAM_ERROR", Message: "the model stream did not return a valid item"}
}

func interruptedStreamFrame(protocol Protocol) Frame {
	body := `{"error":{"type":"UPSTREAM_ERROR","code":"UPSTREAM_ERROR","message":"the model stream was interrupted","status":502}}`
	if protocol == Messages {
		body = `{"type":"error","error":{"type":"UPSTREAM_ERROR","message":"the model stream was interrupted","status":502}}`
	}
	return Frame{Kind: FrameError, Data: []byte(body), Failure: "UPSTREAM_ERROR"}
}

func defaultStreamReason(code int) string {
	switch code {
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusTooManyRequests:
		return "RATE_LIMITED"
	case http.StatusServiceUnavailable:
		return "ENFORCEMENT_UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	case 499:
		return "CANCELED"
	default:
		return "UPSTREAM_ERROR"
	}
}

func jsonObject(data []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(data), []byte{'{'}) && json.Valid(data)
}
