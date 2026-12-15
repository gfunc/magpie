package tokengateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
)

func (c *externalClient) Stream(ctx context.Context, call ModelCall, emit func(Frame) error) error {
	if err := validateStreamCall(call, emit); err != nil {
		return err
	}
	path := externalUnaryRoutes[call.Protocol] + url.PathEscape(call.ModelID) + ":stream"
	req, err := c.request(ctx, http.MethodPost, path, call.Body, call.Key)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return unavailable()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	// A POST with an idempotency key and GetBody can be replayed by net/http.
	req.GetBody = nil
	resp, err := c.client.Do(req)
	if ctx.Err() != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return ctx.Err()
	}
	if err != nil {
		return unavailable()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return externalStreamRefusal(ctx, resp)
	}
	if media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || media != "text/event-stream" {
		return invalidStream()
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, maxStreamMessage)
	lines.Split(completeSSELine)
	return receiveFrames(ctx, call.Protocol, func() (Frame, error) {
		return readBFFFrame(lines, call.Protocol)
	}, emit)
}

func completeSSELine(data []byte, eof bool) (int, []byte, error) {
	if eof && len(data) > 0 && bytes.IndexByte(data, '\n') < 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return bufio.ScanLines(data, eof)
}

func readBFFFrame(lines *bufio.Scanner, protocol Protocol) (Frame, error) {
	var data []byte
	for lines.Scan() {
		line := lines.Bytes()
		switch {
		case len(line) == 0:
			if data != nil {
				return decodeBFFFrame(protocol, data)
			}
		case line[0] == ':':
		case data == nil && bytes.HasPrefix(line, []byte("data: ")):
			data = bytes.Clone(line[len("data: "):])
		default:
			return Frame{}, invalidStream()
		}
	}
	if data != nil || lines.Err() != nil {
		return Frame{}, invalidStream()
	}
	return Frame{}, io.EOF
}

type bffModelError struct {
	Type   string `json:"type"`
	Code   string `json:"code"`
	Status int    `json:"status"`
}

func (e bffModelError) reason() string {
	if e.Code != "" {
		return e.Code
	}
	return e.Type
}

func decodeBFFFrame(protocol Protocol, data []byte) (Frame, error) {
	frame := Frame{Kind: FrameDelta, Data: data}
	if protocol == Chat && bytes.Equal(data, []byte("[DONE]")) {
		frame.Kind = FrameTerminal
		return frame, nil
	}
	var payload struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte{'{'}) || json.Unmarshal(data, &payload) != nil {
		return Frame{}, invalidStream()
	}
	if payload.Type == streamTerminals[protocol] && protocol != Chat {
		frame.Kind = FrameTerminal
	} else if payload.Type == "error" || protocol != Messages && len(payload.Error) > 0 {
		var wire bffModelError
		if json.Unmarshal(payload.Error, &wire) == nil && wire.reason() != "" && wire.Status >= 100 && wire.Status <= 599 {
			frame.Kind, frame.Failure = FrameError, wire.reason()
		}
	}
	return frame, nil
}

func externalStreamRefusal(ctx context.Context, resp *http.Response) error {
	if resp.StatusCode < 300 {
		return invalidStream()
	}
	if resp.StatusCode < 400 {
		return unavailable()
	}
	refusal := &Refusal{Status: resp.StatusCode, Reason: defaultStreamReason(resp.StatusCode)}
	const maxRefusal = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusal+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || len(body) > maxRefusal {
		return refusal
	}
	var wire struct {
		Reason string          `json:"reason"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &wire) == nil {
		var modelError bffModelError
		switch {
		case wire.Reason != "":
			refusal.Reason = wire.Reason
			refusal.Message = string(body)
		case json.Unmarshal(wire.Error, &modelError) == nil && modelError.reason() != "":
			refusal.Reason = modelError.reason()
			refusal.Message = string(body)
		}
	}
	return refusal
}
