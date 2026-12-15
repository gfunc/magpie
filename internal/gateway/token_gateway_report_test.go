package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/testenv"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type externalReportBFF struct {
	mu        sync.Mutex
	calls     []externalHTTPCall
	denyOpen  bool
	denyUsage bool
	lateState string
	note      func(string)
}

func (f *externalReportBFF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, externalHTTPCall{method: r.Method, path: r.URL.RequestURI(), header: r.Header.Clone(), body: body})
	f.mu.Unlock()
	if f.note != nil {
		switch {
		case r.URL.Path == "/v1/token-gateway/invocations":
			f.note("open")
		case strings.HasSuffix(r.URL.Path, "/usage-events"):
			f.note("usage")
		case strings.HasSuffix(r.URL.Path, "/cost-events"):
			f.note("cost")
		case strings.HasSuffix(r.URL.Path, "/late-events"):
			f.note("late")
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/v1/token-gateway/invocations" && f.denyOpen {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":403,"reason":"PERMISSION_DENIED","error":"denied"}`)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/usage-events") && f.denyUsage {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"code":503,"error":"uncertain-test-detail"}`)
		return
	}
	var input map[string]any
	json.Unmarshal(body, &input)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/token-gateway/invocations":
		json.NewEncoder(w).Encode(map[string]any{"id": input["id"]})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/usage-events"):
		json.NewEncoder(w).Encode(map[string]any{"event": map[string]any{"id": "ue_1"}, "duplicate": false})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cost-events"):
		json.NewEncoder(w).Encode(map[string]any{"event": map[string]any{"id": "ce_1"}, "duplicate": false})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/late-events"):
		state := f.lateState
		if state == "" {
			state = "pending"
		}
		json.NewEncoder(w).Encode(map[string]any{"event": map[string]any{"id": "ce_late_1"}, "duplicate": false, "counter_state": state})
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/chat/completions/"):
		fmt.Fprint(w, `{"id":"external","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *externalReportBFF) snapshot() []externalHTTPCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]externalHTTPCall(nil), f.calls...)
}

func writeExternalReportConfig(t *testing.T, iamURL, bffOrigin string, providers []string) {
	t.Helper()
	dir := testenv.TempDir(t)
	secret := filepath.Join(dir, "external-secret")
	if err := os.WriteFile(secret, []byte(externalClientSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scopes := []string{
		"gollm:InvokeModelDeployment@gollm::model_deployment/demo/*/*",
		"gollm:ReportUsageEvent@gollm::invocation/*",
		"gollm:ReportCostEvent@gollm::invocation/*",
		"gollm:ViewInvocation@gollm::invocation/*",
		"gollm:CorrectCostEvent@gollm::invocation/*",
		"gollm:ReconcileInvocation@gollm::invocation/*",
	}
	cfg := map[string]any{
		"mode": "external", "iam_token_url": iamURL, "client_id": "extapp:7", "secret_file": secret,
		"audience": "app:2", "bff_origin": bffOrigin, "scope": scopes, "report_provider_ids": providers,
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "token-gateway.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_TOKEN_GATEWAY_CONFIG_FILE", path)
}

type orderedReplyWriter struct {
	*httptest.ResponseRecorder
	once sync.Once
	note func()
}

func (w *orderedReplyWriter) mark() {
	w.once.Do(w.note)
}

func (w *orderedReplyWriter) WriteHeader(code int) {
	w.mark()
	w.ResponseRecorder.WriteHeader(code)
}

func (w *orderedReplyWriter) Write(body []byte) (int, error) {
	w.mark()
	return w.ResponseRecorder.Write(body)
}

func reportEvents() (*[]string, func(string), *sync.Mutex) {
	events := []string{}
	mu := &sync.Mutex{}
	return &events, func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}, mu
}

func TestTokenGatewayTrackedUnaryReportsMeasuredUsage(t *testing.T) {
	fresh(t)
	events, note, eventsMu := reportEvents()
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`}
	local.refuse = func([]byte) (int, string) {
		note("provider")
		return 0, ""
	}
	setup(t, provider.Chat, local)
	p, _, ok := provider.Resolve("fake/m1")
	if !ok {
		t.Fatal("local provider missing")
	}
	p.Key = "local-provider-secret-7f9c"
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
	iamURL, _ := startExternalIAM(t, nil)
	bff := &externalReportBFF{note: note}
	srv := httptest.NewServer(bff)
	t.Cleanup(srv.Close)
	writeExternalReportConfig(t, iamURL, srv.URL, []string{"fake"})
	s := tgServer(t)
	before := map[string][]byte{}
	modes := map[string]os.FileMode{}
	for _, name := range []string{"providers.json", "logins.json", "caller-keys.json", "usage.jsonl"} {
		path := filepath.Join(settings.Dir(), name)
		if raw, err := os.ReadFile(path); err == nil {
			before[name] = raw
			info, _ := os.Stat(path)
			modes[name] = info.Mode()
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"fake/m1","messages":[{"role":"user","content":"hello"}]}`))
	w := &orderedReplyWriter{ResponseRecorder: httptest.NewRecorder(), note: func() { note("reply") }}
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("tracked unary status=%d body=%s", w.Code, w.Body.String())
	}
	calls := bff.snapshot()
	var methods []string
	var openID, openKey, usageKey string
	for _, call := range calls {
		methods = append(methods, call.path)
		switch {
		case call.path == "/v1/token-gateway/invocations":
			var body map[string]any
			json.Unmarshal(call.body, &body)
			openID, _ = body["id"].(string)
			openKey = call.header.Get("Idempotency-Key")
			if attribution, ok := body["attribution"].(map[string]any); ok {
				for _, forbidden := range []string{"tenant", "principal", "credential_id", "external_actor_id", "workspace_id", "run_id", "initiator", "task_id"} {
					if _, present := attribution[forbidden]; present {
						t.Fatalf("open attribution carried %s: %s", forbidden, call.body)
					}
				}
			}
		case strings.HasSuffix(call.path, "/usage-events"):
			usageKey = call.header.Get("Idempotency-Key")
			var body struct {
				Event struct {
					Quantities []struct {
						Kind  string `json:"kind"`
						Value string `json:"value"`
					} `json:"quantities"`
				} `json:"event"`
			}
			json.Unmarshal(call.body, &body)
			if len(body.Event.Quantities) < 2 || body.Event.Quantities[0].Value != "11" || body.Event.Quantities[1].Value != "7" {
				t.Fatalf("measured usage body = %s", call.body)
			}
		case strings.HasSuffix(call.path, "/cost-events") || strings.HasSuffix(call.path, "/late-events"):
			t.Fatalf("an actual was reported without a trusted receipt: %s", call.path)
		}
	}
	if len(calls) != 2 || !strings.HasSuffix(calls[1].path, "/usage-events") {
		t.Fatalf("report routes = %v, want open and usage only", methods)
	}
	if !strings.HasPrefix(openID, "inv_magpie_") || len(openID) != len("inv_magpie_")+32 {
		t.Fatalf("Invocation ID = %q", openID)
	}
	if openKey == "" || usageKey == "" || openKey == usageKey {
		t.Fatalf("open/usage keys = %q/%q", openKey, usageKey)
	}
	if got := w.Header().Get("X-Magpie-Report-Operation"); len(got) != 32 || !strings.HasSuffix(openID, got) {
		t.Fatalf("operation header %q does not correlate %q", got, openID)
	}
	if got := w.Header().Get("X-Magpie-Report-Usage"); got != "ue_1" {
		t.Fatalf("usage header = %q", got)
	}
	eventsMu.Lock()
	order := strings.Join(*events, ",")
	eventsMu.Unlock()
	if order != "open,provider,usage,reply" {
		t.Fatalf("event order = %s, want open,provider,usage,reply", order)
	}
	if local.calls != 1 || local.head.Get("Authorization") != "Bearer local-provider-secret-7f9c" {
		t.Fatalf("provider calls=%d authorization=%q", local.calls, local.head.Get("Authorization"))
	}
	if local.head.Get("X-Magpie-Report-Operation") != "" || local.head.Get("X-Magpie-Report-Usage") != "" {
		t.Fatal("provider received report correlation headers")
	}
	for _, call := range calls {
		if strings.Contains(string(call.body), "local-provider-secret-7f9c") || strings.Contains(string(call.body), externalClientSecret) {
			t.Fatalf("report body leaked a secret: %s", call.body)
		}
		if got := call.header.Get("X-Api-Key"); got != "" {
			t.Fatalf("report carried provider credential %q", got)
		}
	}
	for name, was := range before {
		path := filepath.Join(settings.Dir(), name)
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if name == "usage.jsonl" {
			if !strings.HasPrefix(string(got), string(was)) {
				t.Fatal("usage.jsonl lost existing history")
			}
		} else if string(got) != string(was) {
			t.Fatalf("%s changed", name)
		}
		info, _ := os.Stat(path)
		if info.Mode() != modes[name] {
			t.Fatalf("%s mode changed", name)
		}
		if name != "providers.json" && strings.Contains(string(got), "local-provider-secret-7f9c") || strings.Contains(string(got), externalClientSecret) {
			t.Fatalf("%s leaked a secret", name)
		}
	}
}

func TestTokenGatewayTrackedOpenDenialStopsProvider(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[]}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startExternalIAM(t, nil)
	bff := &externalReportBFF{denyOpen: true}
	srv := httptest.NewServer(bff)
	t.Cleanup(srv.Close)
	writeExternalReportConfig(t, iamURL, srv.URL, []string{"fake"})
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"fake/m1","messages":[]}`, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("open denial status=%d, want 403", w.Code)
	}
	if local.calls != 0 {
		t.Fatalf("provider called %d times after open denial", local.calls)
	}
	calls := bff.snapshot()
	if len(calls) != 1 || calls[0].path != "/v1/token-gateway/invocations" {
		t.Fatalf("BFF calls = %+v, want one open", calls)
	}
}

func TestTokenGatewayTrackedStreamRefusedBeforeProvider(t *testing.T) {
	fresh(t)
	local := &fake{t: t, reply: `data: {"id":"local"}` + "\n\n"}
	setup(t, provider.Chat, local)
	iamURL, _ := startExternalIAM(t, nil)
	bff := &externalReportBFF{}
	srv := httptest.NewServer(bff)
	t.Cleanup(srv.Close)
	writeExternalReportConfig(t, iamURL, srv.URL, []string{"fake"})
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"fake/m1","stream":true,"messages":[]}`, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("tracked stream status=%d, want 400", w.Code)
	}
	if local.calls != 0 || len(bff.snapshot()) != 0 {
		t.Fatalf("tracked stream reached provider=%d BFF=%d", local.calls, len(bff.snapshot()))
	}
}

func TestTokenGatewayRoutedCallIsNotReportedAgain(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[]}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startExternalIAM(t, nil)
	bff := &externalReportBFF{}
	srv := httptest.NewServer(bff)
	t.Cleanup(srv.Close)
	writeExternalReportConfig(t, iamURL, srv.URL, []string{"fake"})
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","messages":[]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("routed status=%d body=%s", w.Code, w.Body.String())
	}
	calls := bff.snapshot()
	if len(calls) != 1 || !strings.Contains(calls[0].path, "/chat/completions/") {
		t.Fatalf("routed execution was reported again: %+v", calls)
	}
	if local.calls != 0 {
		t.Fatalf("routed execution used local provider %d times", local.calls)
	}
}

func TestTokenGatewayFreeInternalUsageHasNoCost(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
	setup(t, provider.Anthropic, local)
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/messages/count_tokens", `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}],"max_tokens":8}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("free internal status=%d body=%s", w.Code, w.Body.String())
	}
	calls := g.snapshot()
	var opens, usage, costs int
	for _, call := range calls {
		switch call.method {
		case "CreateInvocation":
			opens++
		case "ReportUsageEvent":
			usage++
			req := call.request.(*gollmv1.ReportUsageEventRequest)
			if req.GetEvent().GetKind().String() != "USAGE_KIND_INTERNAL" || req.GetEvent().GetProvenance().String() != "USAGE_PROVENANCE_INTERNAL" || len(req.GetEvent().GetQuantities()) != 1 || req.GetEvent().GetQuantities()[0].GetValue() != "1" {
				t.Fatalf("free internal usage = %+v", req.GetEvent())
			}
		case "ReportCostEvent", "ReportLateEvent":
			costs++
		}
	}
	if opens != 1 || usage != 1 || costs != 0 {
		t.Fatalf("free internal open=%d usage=%d costs=%d, want 1/1/0", opens, usage, costs)
	}
	if local.calls != 0 {
		t.Fatalf("free internal reached vendor %d times", local.calls)
	}
}

func TestTokenGatewayFreeInternalDeniedIsNotFreeSuccess(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
	setup(t, provider.Anthropic, local)
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{denyReport: status.New(codes.PermissionDenied, "denied")}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/messages/count_tokens", `{"model":"token-gateway/demo-group","messages":[],"max_tokens":8}`, nil)
	if w.Code == http.StatusOK {
		t.Fatal("denied free-internal report returned success")
	}
	if local.calls != 0 {
		t.Fatalf("denied free-internal reached vendor %d times", local.calls)
	}
	for _, call := range g.snapshot() {
		if call.method == "ReportCostEvent" || call.method == "ReportLateEvent" {
			t.Fatal("denied free-internal emitted a cost")
		}
	}
}

func TestTokenGatewayTrackedReportHeadersStayLocal(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1}}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startExternalIAM(t, nil)
	bff := &externalReportBFF{}
	srv := httptest.NewServer(bff)
	t.Cleanup(srv.Close)
	writeExternalReportConfig(t, iamURL, srv.URL, []string{"fake"})
	_, secrets := newCaller(t, "held")
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"fake/m1","messages":[]}`, map[string]string{"Authorization": "Bearer " + secrets[0]})
	if w.Code != http.StatusOK {
		t.Fatalf("keyed tracked status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Magpie-Report-Operation") != "" || w.Header().Get("X-Magpie-Report-Usage") != "" {
		t.Fatalf("keyed caller received report correlation: %+v", w.Header())
	}
	if len(bff.snapshot()) != 2 {
		t.Fatalf("keyed tracked reports = %d, want open and usage", len(bff.snapshot()))
	}
}

func TestTokenGatewayExternalFreeInternalUsageHasNoCost(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
	setup(t, provider.Anthropic, local)
	iamURL, _ := startExternalIAM(t, nil)
	bff := &externalReportBFF{}
	srv := httptest.NewServer(bff)
	t.Cleanup(srv.Close)
	writeExternalReportConfig(t, iamURL, srv.URL, nil)
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/messages/count_tokens", `{"model":"token-gateway/demo-group","messages":[],"max_tokens":8}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("external free internal status=%d body=%s", w.Code, w.Body.String())
	}
	calls := bff.snapshot()
	if len(calls) != 2 || calls[0].path != "/v1/token-gateway/invocations" || !strings.HasSuffix(calls[1].path, "/usage-events") {
		t.Fatalf("external free internal routes = %+v", calls)
	}
	var usage struct {
		Event struct {
			Kind       string `json:"kind"`
			Provenance string `json:"provenance"`
			Quantities []struct {
				Value string `json:"value"`
			} `json:"quantities"`
		} `json:"event"`
	}
	if err := json.Unmarshal(calls[1].body, &usage); err != nil {
		t.Fatal(err)
	}
	if usage.Event.Kind != "USAGE_KIND_INTERNAL" || usage.Event.Provenance != "USAGE_PROVENANCE_INTERNAL" || len(usage.Event.Quantities) != 1 || usage.Event.Quantities[0].Value != "1" {
		t.Fatalf("external free internal usage = %s", calls[1].body)
	}
	if local.calls != 0 {
		t.Fatalf("external free internal reached vendor %d times", local.calls)
	}
}
