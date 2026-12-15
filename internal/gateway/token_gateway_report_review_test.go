package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/encoding/protojson"
)

type reportRouteVendor struct {
	mu   sync.Mutex
	seen []externalHTTPCall
	note func(string)
}

func (v *reportRouteVendor) serve(ctype, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v.note("provider")
		raw, _ := io.ReadAll(r.Body)
		v.mu.Lock()
		v.seen = append(v.seen, externalHTTPCall{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: raw})
		v.mu.Unlock()
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("X-Magpie-Report-Operation", "vendor-operation-must-not-escape")
		w.Header().Set("X-Magpie-Report-Usage", "vendor-usage-must-not-escape")
		if strings.HasPrefix(ctype, "text/event-stream") {
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, body)
	}
}

func (v *reportRouteVendor) calls() []externalHTTPCall {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]externalHTTPCall(nil), v.seen...)
}

func reportReviewServer(t *testing.T, bff *externalReportBFF, tracked ...string) *Server {
	t.Helper()
	iam, _ := startExternalIAM(t, nil)
	bffHTTP := httptest.NewServer(bff)
	t.Cleanup(bffHTTP.Close)
	writeExternalReportConfig(t, iam, bffHTTP.URL, tracked)
	return tgServer(t)
}

func TestTokenGatewayReviewTrackedUnaryRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, path, upstream, content, request, reply, replyPart, authHeader, auth string
		kind                                                                       gollmv1.UsageKind
		quantities                                                                 map[string]string
	}{
		{
			name: "embeddings", path: "/v1/embeddings", upstream: "/v1/embeddings", content: "application/json",
			request: `{"model":"relay/m1","input":["first"]}`, reply: `{"data":[{"embedding":[0.5]}],"usage":{"prompt_tokens":11}}`,
			authHeader: "Authorization", auth: "Bearer vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_EMBEDDING, quantities: map[string]string{"input": "11", "output": "0"},
		},
		{
			name: "rerank", path: "/v1/rerank", upstream: "/v1/rerank", content: "application/json",
			request: `{"model":"relay/m1","query":"q","documents":["d"]}`, reply: `{"results":[{"index":0,"relevance_score":0.7}],"meta":{"billed_units":{"input_tokens":23}}}`,
			authHeader: "Authorization", auth: "Bearer vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_RERANK, quantities: map[string]string{"input": "23", "output": "0"},
		},
		{
			name: "decisions", path: "/v1/decisions", upstream: "/openai/v1/decisions", content: "application/json",
			request: decisionAsked("azure/luna-deploy"), reply: decisionAnswer, authHeader: "api-key", auth: "vendor-key",
			kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "150", "output": "0", "cache_read": "1000", "cache_write": "50"},
		},
		{
			name: "translated_decisions", path: "/v1/decisions", upstream: "/compatible-mode/v1/systemone", content: "application/json",
			request: parcelDecision, reply: parcelSystemOneReply, replyPart: `"type":"predicate"`, authHeader: "Authorization", auth: "Bearer sk-qwen",
			kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "452", "output": "0"},
		},
		{
			name: "count_tokens", path: "/v1/messages/count_tokens", upstream: "/v1/messages/count_tokens", content: "application/json",
			request: `{"model":"relay/m1","messages":[{"role":"user","content":"count this"}]}`, reply: `{"input_tokens":13}`,
			authHeader: "Authorization", auth: "Bearer vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "13", "output": "0"},
		},
		{
			name: "images", path: "/v1/images/generations", upstream: "/v1/images/generations", content: "application/json",
			request: `{"model":"relay/gpt-image-1","prompt":"draw a square"}`, reply: `{"data":[{"b64_json":"iVBORw0KGgo="}],"usage":{"input_tokens":7,"output_tokens":100}}`, replyPart: `"b64_json":"iVBORw0KGgo="`,
			authHeader: "Authorization", auth: "Bearer vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "7", "output": "100"},
		},
		{
			name: "video_start", path: "/v1/videos", upstream: "/v1/videos", content: "application/json",
			request: `{"model":"relay/video-1","prompt":"a square"}`, reply: `{"id":"video_1","object":"video","status":"queued"}`, replyPart: `"status":"queued"`,
			authHeader: "Authorization", auth: "Bearer vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"request": "1"},
		},
		{
			name: "native_unary", path: NativePath + "relay/v1/chat/completions", upstream: "/v1/chat/completions", content: "application/json",
			request: `{"model":"m1","messages":[{"role":"user","content":"hello"}]}`, reply: `{"id":"local","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7}}`,
			authHeader: "Authorization", auth: "Bearer vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "11", "output": "7"},
		},
		{
			name: "transcriptions", path: "/v1/audio/transcriptions", upstream: "/v1/audio/transcriptions", content: "application/json",
			reply: `{"text":"heard","usage":{"type":"tokens","input_tokens":14,"output_tokens":7}}`, authHeader: "Authorization", auth: "Bearer vendor-key",
			kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "14", "output": "7"},
		},
		{
			name: "translations", path: "/v1/audio/translations", upstream: "/v1/audio/translations", content: "text/plain",
			reply: "translated\n", authHeader: "Authorization", auth: "Bearer vendor-key",
			kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"request": "1"},
		},
		{
			name: "native_unary_speech", path: "/v1/audio/speech", upstream: "/v1beta/models/gemini-2.5-flash-preview-tts:generateContent", content: "application/json",
			request: `{"model":"relay/gemini-2.5-flash-preview-tts","input":"measured speech","voice":"alloy","response_format":"pcm"}`, reply: geminiSpoken,
			authHeader: "x-goog-api-key", auth: "vendor-key", kind: gollmv1.UsageKind_USAGE_KIND_MODEL, quantities: map[string]string{"input": "9", "output": "87"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			events, note, mu := reportEvents()
			v := &reportRouteVendor{note: note}
			handler := v.serve(tc.content, tc.reply)
			id := "relay"
			if tc.name == "translated_decisions" {
				qwenDecision(t, handler)
				id = "qwen-decision"
			} else {
				up := httptest.NewServer(handler)
				t.Cleanup(up.Close)
				p := provider.Provider{ID: id, Name: "Relay", Chat: up.URL + "/v1", Key: "vendor-key", Models: []string{"m1"}}
				switch tc.name {
				case "count_tokens":
					p.Chat, p.Anthropic = "", up.URL
				case "images":
					p.Models = []string{"gpt-image-1"}
				case "video_start":
					p.Models = []string{"video-1"}
				case "decisions":
					var err error
					p, err = provider.FromPreset(provider.AzurePreset)
					if err != nil {
						t.Fatal(err)
					}
					id = p.ID
					p.Key, p.Chat, p.Models = "vendor-key", up.URL+"/openai/v1", []string{"luna-deploy"}
					p.Responses = p.Chat
				case "native_unary_speech":
					p.Chat, p.Gemini, p.Models = "", up.URL+"/v1beta", []string{"gemini-2.5-flash-preview-tts"}
				}
				if err := provider.Save(p); err != nil {
					t.Fatal(err)
				}
				if tc.name == "video_start" {
					if err := provider.SetModelKind(id+"/video-1", provider.KindVideo); err != nil {
						t.Fatal(err)
					}
				}
			}
			bff := &externalReportBFF{note: note}
			s := reportReviewServer(t, bff, id)
			body, contentType := []byte(tc.request), "application/json"
			if tc.request == "" {
				body, contentType = audioFormBody(t, "model", id+"/m1")
			}
			r := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set("Content-Type", contentType)
			r.Header.Set("X-Magpie-Report-Operation", "local-operation-must-not-leave")
			r.Header.Set("X-Magpie-Report-Usage", "local-usage-must-not-leave")
			w := &orderedReplyWriter{ResponseRecorder: httptest.NewRecorder(), note: func() { note("reply") }}
			s.Front().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("%s status=%d body=%s, want successful vendor reply", tc.path, w.Code, w.Body.String())
			}
			switch {
			case tc.name == "native_unary_speech":
				if !bytes.Equal(w.Body.Bytes(), geminiPCM) || w.Header().Get("Content-Type") != "audio/pcm" {
					t.Errorf("native speech returned %d bytes as %q", w.Body.Len(), w.Header().Get("Content-Type"))
				}
			case tc.replyPart != "":
				if !strings.Contains(w.Body.String(), tc.replyPart) {
					t.Errorf("translated reply = %s", w.Body.String())
				}
			default:
				if w.Body.String() != tc.reply {
					t.Errorf("vendor reply changed: %s", w.Body.String())
				}
			}
			mu.Lock()
			order := strings.Join(*events, ",")
			mu.Unlock()
			if order != "open,provider,usage,reply" {
				t.Errorf("%s order = %s, want open,provider,usage,reply", tc.path, order)
			}
			vendor := v.calls()
			if len(vendor) != 1 || vendor[0].path != tc.upstream || vendor[0].header.Get(tc.authHeader) != tc.auth {
				t.Fatalf("vendor got %d calls; expected one to %s with its own credential", len(vendor), tc.upstream)
			}
			if vendor[0].header.Get("X-Magpie-Report-Operation") != "" || vendor[0].header.Get("X-Magpie-Report-Usage") != "" || vendor[0].header.Get("Idempotency-Key") != "" {
				t.Error("vendor got report correlation")
			}
			calls := bff.snapshot()
			if len(calls) != 2 {
				t.Fatalf("BFF got %d calls, want one open and one usage", len(calls))
			}
			open := &gollmv1.CreateInvocationRequest{}
			use := &gollmv1.ReportUsageEventRequest{}
			if err := protojson.Unmarshal(calls[0].body, open); err != nil {
				t.Fatal(err)
			}
			if err := protojson.Unmarshal(calls[1].body, use); err != nil {
				t.Fatal(err)
			}
			op := w.Header().Get("X-Magpie-Report-Operation")
			if len(op) != 32 || open.GetId() != "inv_magpie_"+op || use.GetInvocationId() != open.GetId() || w.Header().Get("X-Magpie-Report-Usage") != "ue_1" {
				t.Errorf("report headers and Invocation disagree: op=%q usage=%q open=%q use=%q", op, w.Header().Get("X-Magpie-Report-Usage"), open.GetId(), use.GetInvocationId())
			}
			for i, verb := range []string{"open", "usage"} {
				if calls[i].header.Get("Idempotency-Key") != "mgp_"+verb+"_"+op || strings.Contains(string(calls[i].body), tc.auth) || strings.Contains(string(calls[i].body), "vendor-key") {
					t.Errorf("%s did not keep a stable key or leaked the vendor key", verb)
				}
			}
			event := use.GetEvent()
			if event.GetKind() != tc.kind || event.GetProvenance() != gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL || event.GetOutcome() != gollmv1.RequestOutcome_REQUEST_OUTCOME_SUCCESS || !event.GetOccurredAt().IsValid() || len(event.GetQuantities()) != len(tc.quantities) {
				t.Errorf("unexpected measured usage: %v", event)
			}
			for _, q := range event.GetQuantities() {
				if tc.quantities[q.GetKind()] != q.GetValue() {
					t.Errorf("quantity %s=%q, want %q", q.GetKind(), q.GetValue(), tc.quantities[q.GetKind()])
				}
			}
		})
	}
}

func TestTokenGatewayReviewTrackedGroupDoesNotSkipReporting(t *testing.T) {
	fresh(t)
	events, note, mu := reportEvents()
	for _, id := range []string{"primary", "tracked", "last"} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			note(id)
			w.Header().Set("Content-Type", "application/json")
			if id != "last" {
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"message":"rate limited"}}`)
				return
			}
			io.WriteString(w, `{"data":[],"usage":{"prompt_tokens":3}}`)
		}))
		t.Cleanup(up.Close)
		if err := provider.Save(provider.Provider{ID: id, Name: id, Chat: up.URL + "/v1", Key: "vendor-key", Models: []string{"embed-test"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := provider.SaveGroup(provider.Group{ID: "reporting", Name: "reporting", Members: []string{"primary/embed-test", "tracked/embed-test", "last/embed-test"}, Routing: "order"}); err != nil {
		t.Fatal(err)
	}
	bff := &externalReportBFF{note: note}
	s := reportReviewServer(t, bff, "tracked")
	r := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"group/reporting","input":"q"}`))
	w := &orderedReplyWriter{ResponseRecorder: httptest.NewRecorder(), note: func() { note("reply") }}
	s.Handler().ServeHTTP(w, r)
	mu.Lock()
	order := strings.Join(*events, ",")
	mu.Unlock()
	if w.Code != http.StatusTooManyRequests || order != "primary,open,tracked,usage,reply" {
		t.Errorf("group returned status=%d order=%s; want 429 primary,open,tracked,usage,reply", w.Code, order)
	}
}

func TestTokenGatewayReviewTrackedConcurrentCorrelation(t *testing.T) {
	fresh(t)
	_, note, _ := reportEvents()
	vendor := &reportRouteVendor{note: note}
	up := httptest.NewServer(vendor.serve("application/json", `{"data":[],"usage":{"prompt_tokens":2}}`))
	t.Cleanup(up.Close)
	if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Chat: up.URL + "/v1", Key: "vendor-key", Models: []string{"m1"}}); err != nil {
		t.Fatal(err)
	}
	bff := &externalReportBFF{}
	s := reportReviewServer(t, bff, "relay")
	_, keys := newCaller(t, "held")
	h := s.Front()
	const callers = 8
	var replies [callers]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"relay/m1","input":"count this"}`))
			r.RemoteAddr = "127.0.0.1:12345"
			if i%2 == 1 {
				r.Header.Set("Authorization", "Bearer "+keys[0])
			}
			h.ServeHTTP(w, r)
			replies[i] = w
		})
	}
	wg.Wait()
	seen := make(map[string]bool)
	for i, w := range replies {
		op, use := w.Header().Get("X-Magpie-Report-Operation"), w.Header().Get("X-Magpie-Report-Usage")
		if w.Code != 200 || i%2 == 1 && (op != "" || use != "") || i%2 == 0 && (len(op) != 32 || use != "ue_1" || seen[op]) {
			t.Errorf("caller %d got status=%d operation=%q usage=%q", i, w.Code, op, use)
		}
		if op != "" {
			seen[op] = true
		}
	}
	opened, measured := map[string]int{}, map[string]int{}
	for _, c := range bff.snapshot() {
		if after, ok := strings.CutPrefix(c.header.Get("Idempotency-Key"), "mgp_open_"); ok && c.path == "/v1/token-gateway/invocations" {
			open := &gollmv1.CreateInvocationRequest{}
			if err := protojson.Unmarshal(c.body, open); err != nil || open.GetId() != "inv_magpie_"+after {
				t.Errorf("open does not match its key: %s (%v)", c.body, err)
			}
			opened[after]++
		} else if after, ok := strings.CutPrefix(c.header.Get("Idempotency-Key"), "mgp_usage_"); ok && c.path == "/v1/token-gateway/invocations/inv_magpie_"+after+"/usage-events" {
			measured[after]++
		} else {
			t.Errorf("report path does not match its key: %s", c.path)
		}
	}
	if len(opened) != callers || len(measured) != callers || len(vendor.calls()) != callers {
		t.Fatalf("unique opens=%d usage=%d vendor calls=%d, want %d each", len(opened), len(measured), len(vendor.calls()), callers)
	}
	for op := range opened {
		if opened[op] != 1 || measured[op] != 1 {
			t.Errorf("operation %q: open=%d usage=%d, want one each", op, opened[op], measured[op])
		}
	}
	for op := range seen {
		if opened[op] != 1 {
			t.Errorf("client operation %q has no matching open", op)
		}
	}
}

func TestTokenGatewayReviewTrackedSystemOneClassifier(t *testing.T) {
	fresh(t)
	events, note, mu := reportEvents()
	v := &reportRouteVendor{note: note}
	qwenDecision(t, v.serve("application/json", parcelSystemOneReply))
	bff := &externalReportBFF{note: note}
	s := reportReviewServer(t, bff, "qwen-decision")
	p, model, err := provider.RouteDecider("qwen-decision/decision-model-preview")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.systemOne(t.Context(), p, model, []byte(`{"model":"decision-model-preview","state":"check the parcel","questions":{"damaged":{"type":"noul","instructions":"Is it damaged?"}}}`))
	if err != nil || !strings.Contains(string(b), `"input_tokens":452`) {
		t.Fatalf("classifier returned an unexpected result: %s %v", b, err)
	}
	note("reply")
	mu.Lock()
	order := strings.Join(*events, ",")
	mu.Unlock()
	if order != "open,provider,usage,reply" {
		t.Errorf("classifier order = %s, want open,provider,usage,reply", order)
	}
}

func TestTokenGatewayReviewTrackedVendorStreams(t *testing.T) {
	_, vendor, arkHits := agentPlan(t)
	bff := &externalReportBFF{}
	s := reportReviewServer(t, bff, "volcengine", "relay")
	w := tgDo(t, s, http.MethodPost, "/v1/audio/speech", `{"model":"volcengine/doubao-seed-tts-2.0","voice":"alloy","input":"read this"}`, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("vendor chunked speech status=%d, want 400 before send", w.Code)
	}
	body, ctype := planAudioForm(t, "voice.mp3", []byte("ID3\x04mp3-bytes"), "model", "volcengine/doubao-seed-asr-2.0")
	code, _, _ := postAudio(t, s, "/v1/audio/transcriptions", ctype, body)
	if code != http.StatusBadRequest {
		t.Errorf("vendor ASR socket status=%d, want 400 before send", code)
	}
	if calls, _, _ := vendor.seen(); len(calls) != 0 || arkHits() != 0 {
		t.Errorf("streaming audio reached vendor: speech=%v Ark=%d", calls, arkHits())
	}
	_, note, _ := reportEvents()
	v := &reportRouteVendor{note: note}
	up := httptest.NewServer(v.serve("application/json", `{}`))
	t.Cleanup(up.Close)
	if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Chat: up.URL + "/v1", Key: "vendor-key", Models: []string{"m1"}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=relay/m1", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	result := httptest.NewRecorder()
	s.Handler().ServeHTTP(result, r)
	if result.Code != http.StatusBadRequest || len(v.calls()) != 0 {
		t.Errorf("realtime to tracked provider: status=%d vendor calls=%d, want 400 and none", result.Code, len(v.calls()))
	}
	if calls := bff.snapshot(); len(calls) != 0 {
		t.Errorf("known local streams contacted BFF %d times", len(calls))
	}
}

func TestTokenGatewayReviewTrackedRetrievalRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, path, request, content, reply, order string
		tracked, denyOpen, denyUsage, keyed        bool
		status                                     int
	}{
		{"open_denied", "/v1/embeddings", `{"model":"relay/m1","input":"x"}`, "application/json", `{"data":[]}`, "open,reply", true, true, false, false, 403},
		{"usage_uncertain", "/v1/rerank", `{"model":"relay/m1","query":"q","documents":["x"]}`, "application/json", `{"results":[],"usage":{"input_tokens":2}}`, "open,provider,usage,reply", true, false, true, false, 503},
		{"keyed_unary", "/v1/embeddings", `{"model":"relay/m1","input":"x"}`, "application/json", `{"data":[],"usage":{"prompt_tokens":2}}`, "open,provider,usage,reply", true, false, false, true, 200},
		{"tracked_speech_audio", "/v1/audio/speech", `{"model":"relay/m1","input":"x","voice":"alloy"}`, "audio/mpeg", "vendor-audio", "reply", true, false, false, false, 400},
		{"tracked_speech_sse", "/v1/audio/speech", `{"model":"relay/m1","input":"x","voice":"alloy","stream_format":"sse"}`, "text/event-stream", "data: vendor-audio\n\n", "reply", true, false, false, false, 400},
		{"tracked_transcription_stream", "/v1/audio/transcriptions", "", "text/event-stream", "data: vendor-text\n\n", "reply", true, false, false, false, 400},
		{"unexpected_sse", "/v1/embeddings", `{"model":"relay/m1","input":"x"}`, "text/event-stream; charset=utf-8", "data: unexpected-vendor-stream\n\n", "open,provider,reply", true, false, false, false, 502},
		{"mislabelled_sse", "/v1/audio/transcriptions", "", "application/json", "data: unexpected-vendor-stream\n\n", "open,provider,reply", true, false, false, false, 502},
		{"native_stream", NativePath + "relay/v1/chat/completions", `{"model":"m1","messages":[],"stream":true}`, "text/event-stream", "data: vendor-stream\n\n", "reply", true, false, false, false, 400},
		{"chat_unexpected_sse", "/v1/chat/completions", `{"model":"relay/m1","messages":[]}`, "text/event-stream", "data: {\"id\":\"vendor-stream\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "open,provider,reply", true, false, false, false, 502},
		{"untracked_speech", "/v1/audio/speech", `{"model":"relay/m1","input":"x","voice":"alloy","stream_format":"sse"}`, "text/event-stream", "data: vendor-audio\n\n", "provider,reply", false, false, false, false, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			events, note, mu := reportEvents()
			v := &reportRouteVendor{note: note}
			up := httptest.NewServer(v.serve(tc.content, tc.reply))
			t.Cleanup(up.Close)
			if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Chat: up.URL + "/v1", Key: "vendor-key", Models: []string{"m1"}}); err != nil {
				t.Fatal(err)
			}
			ids := []string{"other"}
			if tc.tracked {
				ids = []string{"relay"}
			}
			bff := &externalReportBFF{note: note, denyOpen: tc.denyOpen, denyUsage: tc.denyUsage}
			s := reportReviewServer(t, bff, ids...)
			body, ctype := []byte(tc.request), "application/json"
			if tc.request == "" {
				fields := []string{"model", "relay/m1"}
				if tc.name == "tracked_transcription_stream" {
					fields = append(fields, "stream", "true")
				}
				body, ctype = audioFormBody(t, fields...)
			}
			r := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set("Content-Type", ctype)
			if tc.keyed {
				_, keys := newCaller(t, "held")
				r.Header.Set("Authorization", "Bearer "+keys[0])
			}
			w := &orderedReplyWriter{ResponseRecorder: httptest.NewRecorder(), note: func() { note("reply") }}
			s.Front().ServeHTTP(w, r)
			mu.Lock()
			order := strings.Join(*events, ",")
			mu.Unlock()
			if w.Code != tc.status || order != tc.order {
				t.Errorf("status=%d order=%s; want %d %s", w.Code, order, tc.status, tc.order)
			}
			if tc.status != 200 && (strings.Contains(w.Body.String(), tc.reply) || strings.Contains(w.Body.String(), "uncertain-test-detail")) {
				t.Errorf("refusal leaked vendor reply or reporter error: %s", w.Body.String())
			}
			if tc.status == 200 && w.Body.String() != tc.reply {
				t.Errorf("vendor reply changed: %s", w.Body.String())
			}
			op, use := w.Header().Get("X-Magpie-Report-Operation"), w.Header().Get("X-Magpie-Report-Usage")
			if use != "" || (tc.denyUsage || tc.status == 502) && len(op) != 32 || (!tc.denyUsage && tc.status != 502) && op != "" {
				t.Errorf("unexpected report correlation on %s: operation=%q usage=%q", tc.name, op, use)
			}
		})
	}
}
