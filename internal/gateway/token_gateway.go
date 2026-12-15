package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/masking"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/tokengateway"
	"github.com/yetone/magpie/internal/usage"
)

// loadTokenGateway reads the immutable configuration once at startup and dials
// the selected client. A configuration fault or a local provider named
// token-gateway is held as a fault so a recognized target fails closed; the
// local provider store is never shadowed or rewritten.
func (s *Server) loadTokenGateway() {
	cfg, ok, err := tokengateway.LoadFromEnv()
	if !ok {
		return
	}
	if err != nil {
		s.tokenGatewayErr = err
		return
	}
	for _, p := range provider.All() {
		if p.ID == "token-gateway" {
			s.tokenGatewayErr = errors.New("tokengateway: a local provider named token-gateway conflicts with the gateway target prefix")
			return
		}
	}
	var client tokengateway.ModelClient
	var closeFn func() error
	switch cfg.Mode {
	case "managed":
		client, closeFn, err = tokengateway.DialManaged(context.Background(), cfg)
	case "external":
		var externalCfg tokengateway.ExternalConfig
		externalCfg, err = cfg.External()
		if err == nil {
			client, closeFn, err = tokengateway.DialExternal(context.Background(), externalCfg)
		}
	default:
		err = errors.New("tokengateway: unsupported mode")
	}
	if err != nil {
		s.tokenGatewayErr = err
		return
	}
	s.tokenGateway, s.tokenGatewayClose = client, closeFn
	if reporter, ok := client.(tokengateway.Reporter); ok {
		s.tokenGatewayReporter = reporter
	}
	if cfg.Mode == "external" {
		s.tokenGatewayReportIDs = map[string]bool{}
		for _, id := range cfg.ReportProviderIDs {
			s.tokenGatewayReportIDs[id] = true
		}
	}
}

// tokenGatewayEnabled reports whether a token-gateway configuration was loaded
// (or attempted). With no configuration the feature is off and a
// token-gateway target takes the legacy unknown-model path.
func (s *Server) tokenGatewayEnabled() bool {
	return s.tokenGateway != nil || s.tokenGatewayErr != nil
}

// CloseTokenGateway releases the selected adapter's resources. It is safe to
// call when the feature is off.
func (s *Server) CloseTokenGateway() error {
	if s.tokenGatewayClose == nil {
		return nil
	}
	return s.tokenGatewayClose()
}

// tokenGatewayProtocol maps the ingress protocol to the gateway's public
// protocol. Gemini and the media protocols are not served by the gateway
// surface and fail closed.
func tokenGatewayProtocol(from provider.Protocol) (tokengateway.Protocol, bool) {
	switch from {
	case provider.Chat:
		return tokengateway.Chat, true
	case provider.Responses:
		return tokengateway.Responses, true
	case provider.Anthropic:
		return tokengateway.Messages, true
	default:
		return "", false
	}
}

// serveTokenGateway routes one recognized token-gateway target to the selected
// client. The ingress auth checks ran in the middleware before serve; this
// applies the key's model restriction and masking, then sends the exact
// post-transform protocol bytes. A refusal, fault, or unsupported protocol
// fails closed: it never falls back to a local provider.
func (s *Server) serveTokenGateway(w http.ResponseWriter, r *http.Request, from provider.Protocol, proto tokengateway.Protocol, body []byte, id string, start time.Time) {
	who, agent := callerOf(r), agentOf(r)
	usage.Saw(agent)
	target := tokengateway.TargetPrefix + id
	call := Call{Time: start, From: from, Model: target, Agent: who.agent, Via: who.via,
		Kind: requestCallKind(r.Header, requestSessionMetadata(r.Header, body)), headers: headerLogOf(r.Context())}
	record := func() {
		call.Millis = time.Since(start).Milliseconds()
		s.record(call)
		rec := usage.Record{Time: start, Agent: call.Agent, Via: call.Via, Provider: "token-gateway", Model: target,
			Requested: target, Input: call.Usage.Input, Output: call.Usage.Output, CacheRead: call.Usage.CacheRead,
			CacheWrite: call.Usage.CacheWrite, Reasoning: call.Usage.Reasoning, Millis: call.Millis, Status: call.Status,
			Session: sessionOf(r.Header), NativeSession: nativeSessionOf(r.Header), Kind: call.Kind, Endpoint: "/v1/token-gateway"}
		canceledAs(&rec, call.Status, call.Error)
		appendUsage(r, rec)
	}
	refuse := func(status int, msg string) {
		call.Status, call.Error = status, msg
		writeError(w, from, status, msg)
		record()
	}

	if s.tokenGateway == nil {
		msg := "token-gateway is not configured"
		if s.tokenGatewayErr != nil {
			msg = s.tokenGatewayErr.Error()
		}
		refuse(http.StatusServiceUnavailable, msg)
		return
	}
	stream := streamOf(body)
	if stream && (!proto.SupportsStreaming() || !tokenGatewaySSERoute(r)) {
		call.Status, call.Error = http.StatusBadRequest, "STREAM_UNSUPPORTED"
		writeTokenGatewayStreamRefusal(w, &tokengateway.Refusal{Status: call.Status, Reason: call.Error, Message: "token-gateway does not serve streaming on this route"})
		record()
		return
	}
	if keyWho, held := keyHolds(r); held {
		if _, spent := keyWho.SpentOn(target); spent || !allows(keyWho, target) {
			st, msg := keyModelRefusal(w, keyWho, target)
			call.Status, call.Error = st, "model not allowed for the gateway key"
			writeError(w, from, st, msg)
			record()
			return
		}
	}

	ctx := masking.WithRoute(r.Context(), target)
	rw, masked, done, _, err := redactedHits(ctx, w, body)
	if err != nil {
		refuse(maskStatus(err), err.Error())
		return
	}
	defer done()
	w, body = rw, masked

	key := r.Header.Get("Idempotency-Key")
	if stream {
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) > 1 || len(keys) == 1 && !tokengateway.ValidStreamKey(key) {
			refuse(http.StatusBadRequest, "Idempotency-Key must be one value of 1-255 printable ASCII bytes without a comma or outer whitespace")
			return
		}
	}
	if key == "" {
		key = randomHex(16)
	}
	if !tokengateway.ValidKey(key) {
		refuse(http.StatusBadRequest, "Idempotency-Key must be 1-255 printable ASCII bytes")
		return
	}

	modelCall := tokengateway.ModelCall{Protocol: proto, ModelID: id, Body: body, Key: key}
	if stream {
		s.streamTokenGateway(w, r, modelCall, &call)
		record()
		return
	}
	reply, err := s.tokenGateway.Unary(r.Context(), modelCall)
	if err != nil {
		var refusal *tokengateway.Refusal
		if errors.As(err, &refusal) {
			call.Status, call.Error = refusal.Status, refusal.Reason
			writeTokenGatewayRefusal(w, from, refusal)
			record()
			return
		}
		refuse(http.StatusServiceUnavailable, "token gateway unavailable")
		return
	}

	call.Provider, call.To = "token-gateway", "token-gateway"
	call.Status = reply.Status
	call.Usage = tokenGatewayUsage(from, reply.Body)
	w.Header().Set(providerHeader, "token-gateway")
	w.Header().Set(modelHeader, target)
	for _, h := range reply.Headers {
		for _, v := range h.Values {
			w.Header().Add(h.Name, v)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(reply.Status)
	w.Write(reply.Body)
	record()
}

// writeTokenGatewayRefusal relays the upstream refusal's status and protocol
// error body. A refusal with no protocol object is said in the ingress API's
// own error shape.
func writeTokenGatewayRefusal(w http.ResponseWriter, from provider.Protocol, refusal *tokengateway.Refusal) {
	msg := strings.TrimSpace(refusal.Message)
	if json.Valid([]byte(msg)) && strings.HasPrefix(msg, "{") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(refusal.Status)
		w.Write([]byte(msg))
		return
	}
	if msg == "" {
		msg = refusal.Reason
	}
	writeError(w, from, refusal.Status, msg)
}

// tokenGatewayUsage reads the measured usage from a protocol reply body, the
// way the local accounting reads a vendor's: chat-shaped protocols in
// OpenAI's names, Messages in Anthropic's.
func tokenGatewayUsage(from provider.Protocol, body []byte) Usage {
	u := gjson.GetBytes(body, "usage")
	if !u.Exists() {
		return Usage{}
	}
	raw := []byte(u.Raw)
	if from == provider.Anthropic {
		var au aUsage
		if json.Unmarshal(raw, &au) == nil {
			return au.usage()
		}
		return Usage{}
	}
	var cu cUsage
	if json.Unmarshal(raw, &cu) == nil {
		return cu.usage()
	}
	return Usage{}
}

// serveTokenGatewayRetrieval routes an embeddings or rerank target to the
// selected client. It shares the unary path's checks and accounting.
func (s *Server) serveTokenGatewayRetrieval(w http.ResponseWriter, r *http.Request, path string, body []byte, id string, start time.Time) {
	proto := tokengateway.Rerank
	if path == "/embeddings" {
		proto = tokengateway.Embeddings
	}
	s.serveTokenGateway(w, r, provider.Chat, proto, body, id, start)
}

// tokenGatewayModelObjects lists the public gateway models under the local
// prefix, held to the calling key's models as the local list is. It returns
// nil when the feature is off or the list cannot be read.
func (s *Server) tokenGatewayModelObjects(r *http.Request) []map[string]any {
	if s.tokenGateway == nil {
		return nil
	}
	page, err := s.tokenGateway.List(r.Context())
	if err != nil {
		return nil
	}
	who, held := keyListHolds(r)
	var out []map[string]any
	for _, m := range page.Models {
		id := tokengateway.TargetPrefix + m.ModelID
		if held && !access.ModelAllowed(who.Models, id) {
			continue
		}
		name := m.DisplayName
		if name == "" {
			name = m.ModelID
		}
		out = append(out, map[string]any{
			"id": id, "object": "model", "owned_by": "token-gateway",
			"display_name": name, "magpie_label": name, "type": "model",
			"native_endpoints": []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"},
		})
	}
	return out
}
