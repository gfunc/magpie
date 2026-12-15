package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/yetone/magpie/internal/tokengateway"
	"github.com/yetone/magpie/internal/usage"
)

func tokenGatewaySSERoute(r *http.Request) bool {
	if r.Context().Value(socketOriginKey{}) != nil {
		return false
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/chat/completions", "/v1/responses", "/responses", "/v1/messages", "/messages", CodexPath + "/responses":
		return true
	}
	return false
}

func (s *Server) streamTokenGateway(w http.ResponseWriter, r *http.Request, modelCall tokengateway.ModelCall, call *Call) {
	const eventStream = "text/event-stream"
	w.Header().Set("Cache-Control", "private, no-store")
	controller := http.NewResponseController(w)
	sniff := newSniffer(call.From, eventStream)
	var clientWriteErr error
	err := s.tokenGateway.Stream(r.Context(), modelCall, func(frame tokengateway.Frame) error {
		if call.Status == 0 {
			call.Status = http.StatusOK
			call.Provider, call.To = "token-gateway", "token-gateway"
			h := w.Header()
			h.Set("Content-Type", eventStream)
			h.Set("X-Accel-Buffering", "no")
			h.Set(providerHeader, "token-gateway")
			h.Set(modelHeader, call.Model)
		}
		if frame.Kind == tokengateway.FrameError {
			call.Status = namedStatus(frame.Data)
			if call.Status < 400 {
				call.Status = http.StatusBadGateway
				if frame.Failure == "ENFORCEMENT_UNAVAILABLE" {
					call.Status = http.StatusServiceUnavailable
				}
			}
			call.Error = frame.Failure
		} else {
			sniff.parse(frame.Data)
		}
		var event string
		if modelCall.Protocol == tokengateway.Messages {
			event = topGet(frame.Data, "type").String()
			if strings.ContainsAny(event, "\r\n\x00") {
				event = ""
			}
		}
		data := make([]byte, 0, len("event: \r\ndata: \r\n\r\n")+len(event)+len(frame.Data))
		if event != "" {
			data = append(data, "event: "...)
			data = append(data, event...)
			data = append(data, "\r\n"...)
		}
		data = append(data, "data: "...)
		data = append(data, frame.Data...)
		data = append(data, "\r\n\r\n"...)
		n, err := w.Write(data)
		if err == nil {
			if n != len(data) {
				err = io.ErrShortWrite
			} else {
				err = controller.Flush()
			}
		}
		clientWriteErr = err
		return err
	})
	call.Usage = sniff.usage()
	if err == nil {
		return
	}
	if clientWriteErr != nil || errors.Is(err, context.Canceled) {
		call.Status, call.Error = canceled(r.Context())
		call.Canceled = usage.CanceledBy(call.Status, call.Error)
		return
	}
	var refusal *tokengateway.Refusal
	switch {
	case errors.As(err, &refusal):
	case errors.Is(err, context.DeadlineExceeded):
		refusal = &tokengateway.Refusal{Status: http.StatusGatewayTimeout, Reason: "DEADLINE_EXCEEDED"}
	case errors.Is(err, tokengateway.ErrStreamUnsupported):
		refusal = &tokengateway.Refusal{Status: http.StatusBadRequest, Reason: "STREAM_UNSUPPORTED"}
	default:
		refusal = &tokengateway.Refusal{Status: http.StatusServiceUnavailable, Reason: "ENFORCEMENT_UNAVAILABLE"}
	}
	if call.Status == 0 {
		writeTokenGatewayStreamRefusal(w, refusal)
	}
	call.Status, call.Error = refusal.Status, refusal.Reason
}

func writeTokenGatewayStreamRefusal(w http.ResponseWriter, refusal *tokengateway.Refusal) {
	w.Header().Set("Cache-Control", "private, no-store")
	if strings.HasPrefix(strings.TrimSpace(refusal.Message), "{") && json.Valid([]byte(refusal.Message)) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(refusal.Status)
		io.WriteString(w, refusal.Message)
		return
	}
	msg := refusal.Message
	if msg == "" {
		msg = "the model gateway could not complete the request"
	}
	writeJSON(w, refusal.Status, map[string]any{"code": refusal.Status, "reason": refusal.Reason, "error": msg})
}
