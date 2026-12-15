package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/testenv"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// tgCloser is the lifecycle hook a gateway server with a managed adapter
// exposes. A server without the feature does not implement it.
type tgCloser interface{ CloseTokenGateway() error }

type gollmCall struct {
	method  string
	md      metadata.MD
	modelID string
	body    []byte
	request any
}

type fakeGollm struct {
	gollmv1.UnimplementedModelProxyServiceServer
	gollmv1.UnimplementedReporterServiceServer
	mu            sync.Mutex
	calls         []gollmCall
	status        int
	body          string
	invocationFor func(key string) string
	deny          *status.Status
	denyReport    *status.Status
	list          []*gollmv1.PublicModel
}

func (f *fakeGollm) record(ctx context.Context, method string, req *gollmv1.UnaryRequest) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, gollmCall{method: method, md: md, modelID: req.GetModelId(), body: req.GetBody()})
}

func (f *fakeGollm) answer(ctx context.Context, method string, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	f.record(ctx, method, req)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deny != nil {
		return nil, f.deny.Err()
	}
	inv := ""
	if f.invocationFor != nil {
		key := ""
		if vs := f.calls[len(f.calls)-1].md.Get("idempotency-key"); len(vs) > 0 {
			key = vs[0]
		}
		inv = f.invocationFor(key)
	}
	st := f.status
	if st == 0 {
		st = 200
	}
	return &gollmv1.UnaryResponse{Status: int32(st), Body: []byte(f.body), InvocationId: inv}, nil
}

func (f *fakeGollm) ChatCompletions(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	return f.answer(ctx, "ChatCompletions", req)
}
func (f *fakeGollm) Responses(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	return f.answer(ctx, "Responses", req)
}
func (f *fakeGollm) Messages(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	return f.answer(ctx, "Messages", req)
}
func (f *fakeGollm) Embeddings(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	return f.answer(ctx, "Embeddings", req)
}
func (f *fakeGollm) Rerank(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	return f.answer(ctx, "Rerank", req)
}
func (f *fakeGollm) ListPublicModels(ctx context.Context, _ *gollmv1.ListPublicModelsRequest) (*gollmv1.ListPublicModelsResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, gollmCall{method: "ListPublicModels", md: md})
	return &gollmv1.ListPublicModelsResponse{Models: f.list}, nil
}

func (f *fakeGollm) recordReport(ctx context.Context, method string, request any) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, gollmCall{method: method, md: md, request: request})
}

func (f *fakeGollm) reportDenied() error {
	if f.denyReport != nil {
		return f.denyReport.Err()
	}
	return nil
}

func (f *fakeGollm) CreateInvocation(ctx context.Context, req *gollmv1.CreateInvocationRequest) (*gollmv1.Invocation, error) {
	f.recordReport(ctx, "CreateInvocation", req)
	if err := f.reportDenied(); err != nil {
		return nil, err
	}
	return &gollmv1.Invocation{Id: req.GetId(), Attribution: req.GetAttribution()}, nil
}

func (f *fakeGollm) ReportUsageEvent(ctx context.Context, req *gollmv1.ReportUsageEventRequest) (*gollmv1.ReportUsageEventResponse, error) {
	f.recordReport(ctx, "ReportUsageEvent", req)
	if err := f.reportDenied(); err != nil {
		return nil, err
	}
	return &gollmv1.ReportUsageEventResponse{Event: &gollmv1.UsageEvent{Id: "ue_1", InvocationId: req.GetInvocationId(), Kind: req.GetEvent().GetKind(), Quantities: req.GetEvent().GetQuantities(), Provenance: req.GetEvent().GetProvenance()}}, nil
}

func (f *fakeGollm) ReportCostEvent(ctx context.Context, req *gollmv1.ReportCostEventRequest) (*gollmv1.ReportCostEventResponse, error) {
	f.recordReport(ctx, "ReportCostEvent", req)
	if err := f.reportDenied(); err != nil {
		return nil, err
	}
	return &gollmv1.ReportCostEventResponse{Event: &gollmv1.CostEvent{Id: "ce_1", InvocationId: req.GetInvocationId(), UsageEventId: req.GetEvent().GetUsageEventId(), ProviderCost: req.GetEvent().GetProviderCost(), TenantCharge: req.GetEvent().GetTenantCharge()}}, nil
}

func (f *fakeGollm) BatchReportEvents(ctx context.Context, req *gollmv1.BatchReportEventsRequest) (*gollmv1.BatchReportEventsResponse, error) {
	f.recordReport(ctx, "BatchReportEvents", req)
	if err := f.reportDenied(); err != nil {
		return nil, err
	}
	return &gollmv1.BatchReportEventsResponse{}, nil
}

func (f *fakeGollm) ReportLateEvent(ctx context.Context, req *gollmv1.ReportLateEventRequest) (*gollmv1.ReportLateEventResponse, error) {
	f.recordReport(ctx, "ReportLateEvent", req)
	if err := f.reportDenied(); err != nil {
		return nil, err
	}
	return &gollmv1.ReportLateEventResponse{Event: &gollmv1.CostEvent{Id: "ce_late_1", InvocationId: req.GetInvocationId(), UsageEventId: req.GetEvent().GetUsageEventId()}, CounterState: "pending"}, nil
}

func (f *fakeGollm) snapshot() []gollmCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]gollmCall(nil), f.calls...)
}

func startGollm(t *testing.T, f *fakeGollm) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	gollmv1.RegisterModelProxyServiceServer(srv, f)
	gollmv1.RegisterReporterServiceServer(srv, f)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return "http://" + lis.Addr().String()
}

type iamExchange struct {
	mu    sync.Mutex
	forms []url.Values
}

func startIAM(t *testing.T, proof string) (string, *iamExchange) {
	t.Helper()
	ex := &iamExchange{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		ex.mu.Lock()
		ex.forms = append(ex.forms, r.PostForm)
		ex.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":120}`, proof)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/oauth/token", ex
}

func (e *iamExchange) snapshot() []url.Values {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]url.Values(nil), e.forms...)
}

func writeTGConfig(t *testing.T, iamURL, grpcAddr string) {
	t.Helper()
	dir := testenv.TempDir(t)
	secret := filepath.Join(dir, "sa-secret")
	if err := os.WriteFile(secret, []byte("sa-secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]string{
		"mode":            "managed",
		"iam_token_url":   iamURL,
		"client_id":       "sa:1",
		"secret_file":     secret,
		"audience":        "app:2",
		"gollm_grpc_addr": grpcAddr,
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "token-gateway.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_TOKEN_GATEWAY_CONFIG_FILE", path)
}

func tgServer(t *testing.T) *Server {
	t.Helper()
	s := New()
	if c, ok := any(s).(tgCloser); ok {
		t.Cleanup(func() { c.CloseTokenGateway() })
	}
	return s
}

func tgDo(t *testing.T, s *Server, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestTokenGatewayManagedUnaryReachesGollm(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[]}`}
	setup(t, provider.Chat, local)
	iamURL, ex := startIAM(t, "proof-abc")
	g := &fakeGollm{body: `{"id":"gw","choices":[{"message":{"role":"assistant","content":"hi"}}]}`, invocationFor: func(string) string { return "inv_1" }}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	body := `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}]}`
	w := tgDo(t, s, "POST", "/v1/chat/completions", body, nil)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200; body %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"id":"gw"`) {
		t.Fatalf("reply body = %s, want the gateway answer", w.Body.String())
	}
	calls := g.snapshot()
	if len(calls) != 1 || calls[0].method != "ChatCompletions" {
		t.Fatalf("gollm calls = %+v, want one ChatCompletions", calls)
	}
	if calls[0].modelID != "demo-group" {
		t.Fatalf("model_id = %q, want demo-group (prefix stripped once)", calls[0].modelID)
	}
	if string(calls[0].body) != body {
		t.Fatalf("body = %s, want exact protocol bytes %s", calls[0].body, body)
	}
	if got := calls[0].md.Get("authorization"); len(got) != 1 || got[0] != "Bearer proof-abc" {
		t.Fatalf("authorization = %v, want one Bearer proof-abc", got)
	}
	if got := calls[0].md.Get("idempotency-key"); len(got) != 1 || got[0] == "" {
		t.Fatalf("idempotency-key = %v, want one stable key", got)
	}
	if local.calls != 0 {
		t.Fatalf("local provider called %d times, want 0", local.calls)
	}
	forms := ex.snapshot()
	if len(forms) != 1 {
		t.Fatalf("IAM exchanges = %d, want 1", len(forms))
	}
	f := forms[0]
	if f.Get("grant_type") != "urn:ietf:params:oauth:grant-type:token-exchange" ||
		f.Get("client_id") != "sa:1" || f.Get("client_secret") != "sa-secret-value" || f.Get("audience") != "app:2" {
		t.Fatalf("exchange form = %v", f)
	}
	if f.Get("subject_token") != "" || f.Get("scope") != "" || f.Get("actor") != "" || f.Get("requested_actor") != "" {
		t.Fatalf("direct-machine exchange must carry no subject/scope/actor: %v", f)
	}
}

func TestTokenGatewaySameKeyRetryCorrelates(t *testing.T) {
	fresh(t)
	setup(t, provider.Chat, &fake{t: t, ctype: "application/json", reply: `{}`})
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{body: `{"id":"gw"}`, invocationFor: func(key string) string { return "inv_" + key }}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	body := `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}]}`
	hdr := map[string]string{"Idempotency-Key": "key-123"}
	w1 := tgDo(t, s, "POST", "/v1/chat/completions", body, hdr)
	w2 := tgDo(t, s, "POST", "/v1/chat/completions", body, hdr)
	if w1.Code != 200 || w2.Code != 200 {
		t.Fatalf("statuses = %d/%d, want 200/200", w1.Code, w2.Code)
	}
	calls := g.snapshot()
	if len(calls) != 2 {
		t.Fatalf("gollm calls = %d, want 2", len(calls))
	}
	for _, c := range calls {
		if got := c.md.Get("idempotency-key"); len(got) != 1 || got[0] != "key-123" {
			t.Fatalf("idempotency-key = %v, want the reused key-123", got)
		}
	}
}

func TestTokenGatewayDenialNoFallback(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{deny: status.New(codes.PermissionDenied, `{"error":{"message":"denied"}}`)}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	body := `{"model":"token-gateway/m1","messages":[{"role":"user","content":"hello"}]}`
	w := tgDo(t, s, "POST", "/v1/chat/completions", body, nil)
	if w.Code != 403 {
		t.Fatalf("status = %d, want 403; body %s", w.Code, w.Body.String())
	}
	if local.calls != 0 {
		t.Fatalf("local provider called %d times on denial, want 0 (no fallback)", local.calls)
	}
}

func TestTokenGatewayUnsupportedProtocolFailsClosed(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{body: `{}`}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	w := tgDo(t, s, "POST", "/v1beta/models/token-gateway%2Fdemo-group:generateContent", `{"contents":[]}`, nil)
	if w.Code == 200 {
		t.Fatalf("Gemini on a gateway target answered 200, want a closed refusal")
	}
	if local.calls != 0 || len(g.snapshot()) != 0 {
		t.Fatalf("unsupported protocol reached a provider: local=%d gollm=%d", local.calls, len(g.snapshot()))
	}
}

func TestTokenGatewayStreamFailsClosed(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{body: `{}`}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	body := `{"model":"token-gateway/demo-group","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	w := tgDo(t, s, "POST", "/v1/chat/completions", body, nil)
	if w.Code == 200 {
		t.Fatalf("streamed gateway target answered 200, want a closed refusal in this unit")
	}
	if local.calls != 0 {
		t.Fatalf("streamed gateway target fell back to the local provider %d times", local.calls)
	}
}

func TestTokenGatewayDefaultOffLegacy(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
	setup(t, provider.Chat, local)
	s := tgServer(t)

	body := `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}]}`
	w := tgDo(t, s, "POST", "/v1/chat/completions", body, nil)
	if w.Code != 404 {
		t.Fatalf("default-off status = %d, want the legacy 404 unknown model", w.Code)
	}
	if local.calls != 0 {
		t.Fatalf("default-off reached the local provider %d times", local.calls)
	}
}

func TestTokenGatewayModelsList(t *testing.T) {
	fresh(t)
	setup(t, provider.Chat, &fake{t: t, ctype: "application/json", reply: `{}`})
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{list: []*gollmv1.PublicModel{{ModelId: "demo-group", DisplayName: "Demo"}}}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	w := tgDo(t, s, "GET", "/v1/models", "", nil)
	if w.Code != 200 {
		t.Fatalf("models status = %d, want 200", w.Code)
	}
	var l struct {
		Data []struct{ ID string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range l.Data {
		if m.ID == "token-gateway/demo-group" {
			found = true
		}
	}
	if !found {
		t.Fatalf("models list lacks token-gateway/demo-group: %s", w.Body.String())
	}
}

func TestTokenGatewayKeyRestriction(t *testing.T) {
	fresh(t)
	setup(t, provider.Chat, &fake{t: t, ctype: "application/json", reply: `{}`})
	iamURL, _ := startIAM(t, "proof-abc")
	g := &fakeGollm{body: `{"id":"gw"}`}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	keys, secrets := newCaller(t, "Held")
	if _, err := access.Update("models-key", access.Change{Key: keys[0].ID, Models: []string{"token-gateway/allowed"}}); err != nil {
		t.Fatal(err)
	}
	s := tgServer(t)

	body := `{"model":"token-gateway/denied","messages":[{"role":"user","content":"hello"}]}`
	w := tgDo(t, s, "POST", "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer " + secrets[0]})
	if w.Code != 403 {
		t.Fatalf("status = %d, want 403 for a target the key may not use", w.Code)
	}
	if len(g.snapshot()) != 0 {
		t.Fatalf("a refused target reached gollm: %+v", g.snapshot())
	}
}

func TestTokenGatewaySecretStatePreserved(t *testing.T) {
	fresh(t)
	setup(t, provider.Chat, &fake{t: t, ctype: "application/json", reply: `{}`})
	iamURL, _ := startIAM(t, "proof-secret-xyz")
	g := &fakeGollm{body: `{"id":"gw"}`}
	addr := startGollm(t, g)
	writeTGConfig(t, iamURL, addr)
	s := tgServer(t)

	before := map[string][]byte{}
	for _, name := range []string{"providers.json", "logins.json", "caller-keys.json", "usage.jsonl"} {
		if b, err := os.ReadFile(filepath.Join(settings.Dir(), name)); err == nil {
			before[name] = b
		}
	}
	body := `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}]}`
	if w := tgDo(t, s, "POST", "/v1/chat/completions", body, nil); w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	for _, name := range []string{"providers.json", "logins.json", "caller-keys.json"} {
		b, err := os.ReadFile(filepath.Join(settings.Dir(), name))
		if err != nil {
			continue
		}
		if strings.Contains(string(b), "sa-secret-value") || strings.Contains(string(b), "proof-secret-xyz") {
			t.Fatalf("%s holds the IAM secret or a cached proof", name)
		}
		if was, ok := before[name]; ok && string(was) != string(b) {
			t.Fatalf("%s changed across a gateway call", name)
		}
	}
	if b, err := os.ReadFile(filepath.Join(settings.Dir(), "usage.jsonl")); err == nil {
		if strings.Contains(string(b), "sa-secret-value") || strings.Contains(string(b), "proof-secret-xyz") {
			t.Fatal("usage.jsonl holds the IAM secret or a cached proof")
		}
	}
}
