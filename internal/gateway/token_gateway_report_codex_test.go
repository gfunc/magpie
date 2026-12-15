package gateway

import (
	"cmp"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestTokenGatewayCodexRelayReporting(t *testing.T) {
	const usage = `"usage":{"input_tokens":17,"output_tokens":9,"input_tokens_details":{"cached_tokens":5},"output_tokens_details":{"reasoning_tokens":3}}`
	const compaction = `{"id":"cmp_1","object":"response.compaction","output":[],` + usage + `}`
	const response = `{"id":"resp_1","object":"response","output":[],` + usage + `}`
	const request = `{"model":"gpt-5.5","input":"ping"}`
	const stream = `{"model":"gpt-5.5","input":"ping","stream":true}`
	const streamed = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	const chatReply = `{"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":3}}}`

	for _, tc := range []struct {
		name, endpoint, request, reply, wantOrder string
		model, accept                             string
		status                                    int
		saved, shared, denyOpen, denyUsage        bool
		vendorSSE, multipartForm, apiKey          bool
		kind                                      gollmv1.UsageKind
		quantities                                []*gollmv1.Quantity
	}{
		{name: "saved_compaction", endpoint: "/responses/compact", request: request, accept: "application/json, text/event-stream;q=0", reply: compaction, status: 200, saved: true, wantOrder: "open,provider,usage,reply"},
		{name: "own_compaction", endpoint: "/responses/compact", request: request, reply: compaction, status: 200, wantOrder: "open,provider,usage,reply"},
		{name: "own_turn", endpoint: "/responses", request: `{"model":"gpt-5.5","input":"ping","stream":false}`, reply: response, status: 200, wantOrder: "open,provider,usage,reply"},
		{name: "shared_compaction", endpoint: "/responses/compact", request: request, reply: compaction, status: 200, saved: true, shared: true, wantOrder: "open,provider,usage,reply"},
		{name: "saved_open_denied", endpoint: "/responses/compact", request: request, reply: compaction, status: 403, saved: true, denyOpen: true, wantOrder: "open,reply"},
		{name: "own_open_denied", endpoint: "/responses", request: request, reply: response, status: 403, denyOpen: true, wantOrder: "open,reply"},
		{name: "own_stream_refused", endpoint: "/responses", request: stream, reply: streamed, status: 400, vendorSSE: true, wantOrder: "reply"},
		{name: "own_sse_accept_refused", endpoint: "/responses", request: request, accept: "text/event-stream", reply: streamed, status: 400, vendorSSE: true, wantOrder: "reply"},
		{name: "saved_stream_refused", endpoint: "/responses/compact", request: stream, reply: streamed, status: 400, saved: true, vendorSSE: true, wantOrder: "reply"},
		{name: "unexpected_stream_closed", endpoint: "/responses/compact", request: request, reply: streamed, status: 502, vendorSSE: true, wantOrder: "open,provider,reply"},
		{name: "usage_not_confirmed", endpoint: "/responses/compact", request: request, reply: compaction, status: 503, saved: true, denyUsage: true, wantOrder: "open,provider,usage,reply"},
		{name: "memory_summary", endpoint: "/memories/trace_summarize", request: `{"model":"gpt-5.5","traces":[]}`, reply: `{"output":[],` + usage + `}`, status: 200, wantOrder: "open,provider,usage,reply"},
		{name: "image_generation", endpoint: "/images/generations", model: "gpt-image-2", request: `{"model":"gpt-image-2","prompt":"a magpie"}`, reply: `{"data":[],` + usage + `}`, status: 200, wantOrder: "open,provider,usage,reply"},
		{name: "image_edit_stream_refused", endpoint: "/images/edits", request: "true", multipartForm: true, reply: streamed, status: 400, vendorSSE: true, wantOrder: "reply"},
		{name: "image_edit_unary", endpoint: "/images/edits", request: "false", multipartForm: true, model: "gpt-image-2", reply: `{"data":[],` + usage + `}`, status: 200, wantOrder: "open,provider,usage,reply"},
		{name: "realtime_call_refused", endpoint: "/realtime/calls", request: `{"sdp":"v=0\r\n","session":{"model":"gpt-realtime"}}`, reply: `{"ok":true}`, status: 400, wantOrder: "reply"},
		{name: "live_call_refused", endpoint: "/live", apiKey: true, request: `{"sdp":"v=0\r\n","session":{"model":"gpt-realtime"}}`, reply: `{"ok":true}`, status: 400, wantOrder: "reply"},
		{name: "own_api_key", endpoint: "/responses/compact", request: request, reply: compaction, status: 200, apiKey: true, wantOrder: "open,provider,usage,reply"},
		{name: "api_key_chat", endpoint: "/chat/completions", request: `{"model":"gpt-5.5","messages":[{"role":"user","content":"ping"}]}`, reply: chatReply, status: 200, apiKey: true, wantOrder: "open,provider,usage,reply"},
		{name: "api_key_embedding", endpoint: "/embeddings", request: `{"model":"text-embedding-3-small","input":"ping"}`, reply: `{"data":[],"usage":{"prompt_tokens":4,"total_tokens":4}}`, model: "text-embedding-3-small", status: 200, apiKey: true, wantOrder: "open,provider,usage,reply", kind: gollmv1.UsageKind_USAGE_KIND_EMBEDDING, quantities: []*gollmv1.Quantity{{Kind: "input", Unit: "tokens", Value: "4"}, {Kind: "output", Unit: "tokens", Value: "0"}}},
		{name: "api_key_transcription", endpoint: "/audio/transcriptions", request: "false", reply: `{"text":"heard","usage":{"input_tokens":8,"output_tokens":2}}`, model: "gpt-4o-transcribe", status: 200, apiKey: true, multipartForm: true, wantOrder: "open,provider,usage,reply", quantities: []*gollmv1.Quantity{{Kind: "input", Unit: "tokens", Value: "8"}, {Kind: "output", Unit: "tokens", Value: "2"}}},
		{name: "api_key_chat_stream_refused", endpoint: "/chat/completions", request: stream, reply: streamed, status: 400, apiKey: true, vendorSSE: true, wantOrder: "reply"},
		{name: "api_key_transcription_stream_refused", endpoint: "/audio/transcriptions", request: "true", reply: streamed, model: "gpt-4o-transcribe", status: 400, apiKey: true, multipartForm: true, vendorSSE: true, wantOrder: "reply"},
		{name: "api_key_speech_stream_refused", endpoint: "/audio/speech", request: `{"model":"gpt-4o-mini-tts","input":"ping","voice":"coral"}`, reply: "audio bytes", status: 400, apiKey: true, wantOrder: "reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.saved {
				codexSignedIn(t, "spare@example.com")
				if err := provider.SetLoginOn("codex", "me@example.com", false); err != nil {
					t.Fatal(err)
				}
			} else {
				codexSignedIn(t)
			}
			var callerKey string
			if tc.shared {
				_, keys := newCaller(t, "Shared Codex")
				callerKey = keys[0]
			}
			events, note, mu := reportEvents()
			vendor := &reportRouteVendor{note: note}
			ctype := "application/json"
			if tc.vendorSSE {
				ctype = "text/event-stream"
			}
			handler := vendor.serve(ctype, tc.reply)
			trackedID, vendorBase := "codex", CodexPath
			const ownAuth = "Bearer chatgpt-token"
			auth, account := ownAuth, "acct-1"
			if tc.apiKey {
				up := httptest.NewServer(handler)
				t.Cleanup(up.Close)
				old := codexAPIBase
				codexAPIBase = up.URL + "/v1"
				t.Cleanup(func() { codexAPIBase = old })
				trackedID, vendorBase = "openai", "/v1"
				auth, account = "Bearer sk-codex-test", ""
			} else {
				chatgptBase(t, handler)
			}
			requestType, body := "application/json", tc.request
			if tc.multipartForm {
				var form strings.Builder
				mw := multipart.NewWriter(&form)
				if err := mw.WriteField("stream", tc.request); err != nil {
					t.Fatal(err)
				}
				if err := mw.WriteField("model", cmp.Or(tc.model, "gpt-image-2")); err != nil {
					t.Fatal(err)
				}
				if err := mw.Close(); err != nil {
					t.Fatal(err)
				}
				requestType, body = mw.FormDataContentType(), form.String()
			}
			bff := &externalReportBFF{note: note, denyOpen: tc.denyOpen, denyUsage: tc.denyUsage}
			s := reportReviewServer(t, bff, trackedID)
			r := httptest.NewRequest(http.MethodPost, CodexPath+tc.endpoint, strings.NewReader(body))
			r.Host, r.RemoteAddr = "127.0.0.1:3425", "127.0.0.1:45123"
			r.Header.Set("Content-Type", requestType)
			if tc.accept != "" {
				r.Header.Set("Accept", tc.accept)
			}
			r.Header.Set("Authorization", auth)
			if account != "" {
				r.Header.Set("Chatgpt-Account-Id", account)
			}
			r.Header.Set(reportOperationHeader, "previous-client-operation")
			r.Header.Set(reportUsageHeader, "previous-client-usage")
			if tc.shared {
				r.RemoteAddr = "192.0.2.1:45123"
				r.Header.Set("Authorization", "Bearer "+callerKey)
			}
			w := &orderedReplyWriter{ResponseRecorder: httptest.NewRecorder(), note: func() { note("reply") }}
			s.Front().ServeHTTP(w, r)
			mu.Lock()
			order := strings.Join(*events, ",")
			mu.Unlock()
			if w.Code != tc.status || order != tc.wantOrder {
				t.Errorf("status=%d, order=%s; want status=%d, order=%s", w.Code, order, tc.status, tc.wantOrder)
			}
			if tc.status == http.StatusOK && w.Body.String() != tc.reply {
				t.Errorf("unary reply changed: %s", w.Body.String())
			}
			if tc.status != http.StatusOK && (strings.Contains(w.Body.String(), tc.reply) || strings.Contains(w.Body.String(), "uncertain-test-detail")) {
				t.Error("the held vendor reply or raw reporting error reached the client")
			}
			out := vendor.calls()
			if strings.Contains(tc.wantOrder, "provider") && len(out) == 1 {
				h := out[0].header
				if tc.saved {
					account = "acct-2"
				}
				if out[0].path != vendorBase+tc.endpoint || h.Get("Chatgpt-Account-Id") != account {
					t.Errorf("vendor route=%q account=%q, want %s with account %q", out[0].path, h.Get("Chatgpt-Account-Id"), vendorBase+tc.endpoint, account)
				}
				if got := h.Get("Authorization"); got == "" || (got == auth) == tc.saved || strings.Contains(got, "proof-") || callerKey != "" && strings.Contains(got, callerKey) {
					t.Error("vendor did not receive only the selected account's credential")
				}
				if h.Get(reportOperationHeader) != "" || h.Get(reportUsageHeader) != "" || h.Get("Idempotency-Key") != "" {
					t.Error("vendor received reporting headers")
				}
			}
			operation, usageID := w.Header().Get(reportOperationHeader), w.Header().Get(reportUsageHeader)
			if tc.shared || !strings.Contains(tc.wantOrder, "provider") {
				if operation != "" || usageID != "" {
					t.Error("reply exposed report correlation to a shared caller or before dispatch")
				}
			} else if len(operation) != 32 || (usageID == "ue_1") != (tc.status == http.StatusOK) || tc.status != http.StatusOK && usageID != "" {
				t.Errorf("reply correlation: operation=%q usage=%q", operation, usageID)
			}
			if !strings.Contains(tc.wantOrder, "usage") {
				return
			}
			calls := bff.snapshot()
			if len(calls) != 2 {
				t.Fatalf("reporter received %d calls, want one open and one usage", len(calls))
			}
			open := &gollmv1.CreateInvocationRequest{}
			use := &gollmv1.ReportUsageEventRequest{}
			if err := protojson.Unmarshal(calls[0].body, open); err != nil {
				t.Fatal(err)
			}
			if err := protojson.Unmarshal(calls[1].body, use); err != nil {
				t.Fatal(err)
			}
			model := tc.model
			if model == "" {
				model = "gpt-5.5"
			}
			if open.GetAttribution().GetRequestedModel() != trackedID+"/"+model || open.GetAttribution().GetUpstreamModel() != model || open.GetId() != use.GetInvocationId() || !tc.shared && open.GetId() != "inv_magpie_"+operation {
				t.Errorf("open and usage attribution disagree: open=%v invocation=%q", open, use.GetInvocationId())
			}
			if len(out) == 1 && strings.Contains(string(calls[0].body)+string(calls[1].body), strings.TrimPrefix(out[0].header.Get("Authorization"), "Bearer ")) {
				t.Error("reporter received the vendor credential")
			}
			event := use.GetEvent()
			if event.GetKind() != cmp.Or(tc.kind, gollmv1.UsageKind_USAGE_KIND_MODEL) || event.GetProvenance() != gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL || event.GetOutcome() != gollmv1.RequestOutcome_REQUEST_OUTCOME_SUCCESS || !event.GetOccurredAt().IsValid() {
				t.Errorf("usage event classification: %v", event)
			}
			want := []*gollmv1.Quantity{{Kind: "input", Unit: "tokens", Value: "12"}, {Kind: "output", Unit: "tokens", Value: "9"}, {Kind: "cache_read", Unit: "tokens", Value: "5"}, {Kind: "reasoning", Unit: "tokens", Value: "3"}}
			if tc.quantities != nil {
				want = tc.quantities
			}
			if !slices.EqualFunc(event.GetQuantities(), want, func(a, b *gollmv1.Quantity) bool { return proto.Equal(a, b) }) {
				t.Errorf("measured usage=%v, want %v", event.GetQuantities(), want)
			}
		})
	}
}

func TestTokenGatewayCodexFallbackReportsOneExecution(t *testing.T) {
	for _, tc := range []struct {
		name, wantOrder string
		tracked         []string
		status          int
		held            bool
	}{
		{"serve_owns_fallback", "codex,open,fallback,usage,reply", []string{"fallback"}, 200, false},
		{"tracked_relay_does_not_fall_back", "open,codex,usage,reply", []string{"codex", "fallback"}, 429, false},
		{"held_account_never_opens", "open,fallback,usage,reply", []string{"codex", "fallback"}, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codexSignedIn(t)
			events, note, mu := reportEvents()
			chatgptBase(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				note("codex")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"rate limit reached"}}`)
			}))
			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				note("fallback")
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"fallback","object":"response","status":"completed","output":[],"usage":{"input_tokens":9,"output_tokens":1}}`)
			}))
			t.Cleanup(fallback.Close)
			if err := provider.Save(provider.Provider{ID: "fallback", Name: "Fallback", Responses: fallback.URL, Key: "vendor-fallback", Models: []string{"m"}}); err != nil {
				t.Fatal(err)
			}
			if err := provider.Save(provider.Provider{ID: "codex", Fallback: []string{"fallback/m"}}); err != nil {
				t.Fatal(err)
			}
			if tc.held {
				noteCodexHold("me@example.com", http.StatusTooManyRequests, http.Header{"Retry-After": {"60"}}, []byte(`{"error":{"code":"rate_limit_exceeded"}}`), false)
			}
			bff := &externalReportBFF{note: note}
			s := reportReviewServer(t, bff, tc.tracked...)
			r := httptest.NewRequest(http.MethodPost, CodexPath+"/responses", strings.NewReader(`{"model":"gpt-5.5","input":"ping","stream":false}`))
			r.Header.Set("Authorization", "Bearer chatgpt-token")
			r.Header.Set("Chatgpt-Account-Id", "acct-1")
			w := &orderedReplyWriter{ResponseRecorder: httptest.NewRecorder(), note: func() { note("reply") }}
			s.Handler().ServeHTTP(w, r)
			mu.Lock()
			order := strings.Join(*events, ",")
			mu.Unlock()
			if w.Code != tc.status || order != tc.wantOrder {
				t.Errorf("status=%d, order=%s; want status=%d, order=%s", w.Code, order, tc.status, tc.wantOrder)
			}
		})
	}
}

type codexReportStreamBody struct {
	read, closed bool
}

func (b *codexReportStreamBody) Read([]byte) (int, error) {
	b.read = true
	return 0, io.EOF
}

func (b *codexReportStreamBody) Close() error {
	b.closed = true
	return nil
}

func TestTokenGatewayCodexClosesUnexpectedVendorStream(t *testing.T) {
	codexSignedIn(t)
	bff := &externalReportBFF{}
	s := reportReviewServer(t, bff, "codex")
	sse := &codexReportStreamBody{}
	s.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: sse}, nil
	})}
	r := httptest.NewRequest(http.MethodPost, CodexPath+"/responses/compact", strings.NewReader(`{"model":"gpt-5.5","input":"ping"}`))
	r.Header.Set("Authorization", "Bearer chatgpt-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	calls := bff.snapshot()
	if w.Code != http.StatusBadGateway || !sse.closed || sse.read || len(calls) != 1 || calls[0].path != "/v1/token-gateway/invocations" {
		t.Errorf("unexpected SSE: status=%d, body closed=%t, body read=%t, reporter calls=%d; want 502, closed unread, open only", w.Code, sse.closed, sse.read, len(calls))
	}
}

func TestTokenGatewayCodexUntrackedStreamStillRelays(t *testing.T) {
	codexSignedIn(t)
	_, note, _ := reportEvents()
	const reply = "data: {\"type\":\"response.completed\"}\n\n"
	vendor := &reportRouteVendor{note: note}
	chatgptBase(t, vendor.serve("text/event-stream", reply))
	bff := &externalReportBFF{denyOpen: true}
	s := reportReviewServer(t, bff, "another-provider")
	r := httptest.NewRequest(http.MethodPost, CodexPath+"/responses", strings.NewReader(`{"model":"gpt-5.5","input":"ping","stream":true}`))
	r.Header.Set("Authorization", "Bearer chatgpt-token")
	r.Header.Set(reportOperationHeader, "previous-client-operation")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	calls := vendor.calls()
	if w.Code != http.StatusOK || w.Body.String() != reply || len(calls) != 1 || len(bff.snapshot()) != 0 {
		t.Fatalf("untracked stream status=%d, vendor calls=%d, report calls=%d", w.Code, len(calls), len(bff.snapshot()))
	}
	if calls[0].header.Get(reportOperationHeader) != "" || w.Header().Get(reportOperationHeader) != "" || w.Header().Get(reportUsageHeader) != "" {
		t.Error("an untracked relay forwarded a reserved report header")
	}
}

func TestTokenGatewayCodexAuthRelayDoesNotReport(t *testing.T) {
	codexSignedIn(t)
	_, note, _ := reportEvents()
	vendor := &reportRouteVendor{note: note}
	chatgptBase(t, vendor.serve("application/json", `{"ok":true}`))
	bff := &externalReportBFF{denyOpen: true}
	s := reportReviewServer(t, bff, "codex")
	r := httptest.NewRequest(http.MethodPost, CodexPath+"/auth/token", strings.NewReader(`{"grant_type":"refresh_token"}`))
	r.Header.Set("Authorization", "Bearer chatgpt-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || len(vendor.calls()) != 1 || len(bff.snapshot()) != 0 {
		t.Errorf("auth relay status=%d, vendor calls=%d, report calls=%d; want 200, 1, 0", w.Code, len(vendor.calls()), len(bff.snapshot()))
	}
}
