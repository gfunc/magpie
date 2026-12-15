package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/testenv"
	"github.com/yetone/magpie/internal/tokengateway"
)

const externalClientSecret = "external-application-secret"

var externalConfigScopes = []string{
	"gollm:UseModelSet@gollm::model_set/demo-set",
	"gollm:InvokeModelDeployment@gollm::model_deployment/demo/*/*",
	"gollm:ConsumeBudgetPool@gollm::budget_pool/demo-pool",
}

type externalProofReply struct {
	bearer string
	ttl    int64
}

type externalIAMExchange struct {
	mu      sync.Mutex
	forms   []url.Values
	replies []externalProofReply
}

func startExternalIAM(t *testing.T, replies []externalProofReply) (string, *externalIAMExchange) {
	t.Helper()
	ex := &externalIAMExchange{replies: replies}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse IAM form: %v", err)
		}
		ex.mu.Lock()
		ex.forms = append(ex.forms, r.PostForm)
		n := len(ex.forms)
		reply := externalProofReply{bearer: "external-proof", ttl: 120}
		if n <= len(ex.replies) {
			reply = ex.replies[n-1]
		}
		ex.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":%d}`, reply.bearer, reply.ttl)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/oauth/token", ex
}

func (e *externalIAMExchange) snapshot() []url.Values {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]url.Values(nil), e.forms...)
}

func writeExternalTGConfig(t *testing.T, iamURL, bffOrigin string, scopes []string) {
	t.Helper()
	dir := testenv.TempDir(t)
	secret := filepath.Join(dir, "external-secret")
	if err := os.WriteFile(secret, []byte(externalClientSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"mode":          "external",
		"iam_token_url": iamURL,
		"client_id":     "extapp:7",
		"secret_file":   secret,
		"audience":      "app:2",
		"bff_origin":    bffOrigin,
		"scope":         scopes,
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "token-gateway.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_TOKEN_GATEWAY_CONFIG_FILE", path)
}

type externalHTTPCall struct {
	method string
	path   string
	header http.Header
	body   []byte
}

type externalBFFFake struct {
	mu       sync.Mutex
	calls    []externalHTTPCall
	status   int
	body     string
	listBody string
}

func startExternalBFF(t *testing.T, f *externalBFFFake) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read BFF body: %v", err)
		}
		f.mu.Lock()
		f.calls = append(f.calls, externalHTTPCall{method: r.Method, path: r.URL.RequestURI(), header: r.Header.Clone(), body: body})
		status, responseBody, listBody := f.status, f.body, f.listBody
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Content-Language", "en")
		w.Header().Set("X-Adapter-Tag", "adapter-1")
		w.Header().Set("X-Provider-Key", "never-forward")
		w.Header().Set("Authorization", "never-forward")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/token-gateway/models" {
			if listBody == "" {
				listBody = `{"models":[{"model_id":"demo-group","display_name":"Demo","description":"Demo group","status":"MODEL_STATUS_ACTIVE"}],"next_page_token":"next"}`
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, listBody)
			return
		}
		if status == 0 {
			status = http.StatusOK
		}
		if responseBody == "" {
			responseBody = `{"id":"external","choices":[]}`
		}
		w.WriteHeader(status)
		fmt.Fprint(w, responseBody)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *externalBFFFake) snapshot() []externalHTTPCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]externalHTTPCall(nil), f.calls...)
}

func externalGateway(t *testing.T, replies []externalProofReply, bff *externalBFFFake) (*fake, *externalIAMExchange, *Server) {
	t.Helper()
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[]}`}
	setup(t, provider.Chat, local)
	iamURL, ex := startExternalIAM(t, replies)
	srv := startExternalBFF(t, bff)
	writeExternalTGConfig(t, iamURL, srv.URL, externalConfigScopes)
	return local, ex, tgServer(t)
}

func TestTokenGatewayExternalUnaryProtocolsAndGrant(t *testing.T) {
	bff := &externalBFFFake{}
	local, ex, s := externalGateway(t, []externalProofReply{{bearer: "external-proof", ttl: 120}}, bff)
	cases := []struct {
		path  string
		body  string
		route string
		key   string
	}{
		{path: "/v1/chat/completions", body: `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}]}`, route: "/v1/token-gateway/chat/completions/demo-group", key: "key-chat"},
		{path: "/v1/responses", body: `{"model":"token-gateway/demo-group","input":"hello"}`, route: "/v1/token-gateway/responses/demo-group", key: "key-responses"},
		{path: "/v1/messages", body: `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}],"max_tokens":8}`, route: "/v1/token-gateway/messages/demo-group", key: "key-messages"},
		{path: "/v1/embeddings", body: `{"model":"token-gateway/demo-group","input":"hello"}`, route: "/v1/token-gateway/embeddings/demo-group", key: "key-embeddings"},
		{path: "/v1/rerank", body: `{"model":"token-gateway/demo-group","query":"q","documents":["d"]}`, route: "/v1/token-gateway/rerank/demo-group", key: "key-rerank"},
	}
	for i, tc := range cases {
		w := tgDo(t, s, http.MethodPost, tc.path, tc.body, map[string]string{"Idempotency-Key": tc.key})
		if w.Code != http.StatusOK || w.Body.String() != `{"id":"external","choices":[]}` {
			t.Fatalf("%s status=%d body=%s", tc.path, w.Code, w.Body.String())
		}
		if i == 0 {
			if got := w.Header().Get("Content-Language"); got != "en" {
				t.Fatalf("Content-Language = %q", got)
			}
			if got := w.Header().Get("X-Adapter-Tag"); got != "adapter-1" {
				t.Fatalf("X-Adapter-Tag = %q", got)
			}
			if got := w.Header().Get("X-Provider-Key"); got != "" {
				t.Fatalf("provider header leaked: %q", got)
			}
			if got := w.Header().Get("Authorization"); got != "" {
				t.Fatalf("upstream authorization leaked: %q", got)
			}
		}
	}
	calls := bff.snapshot()
	if len(calls) != len(cases) {
		t.Fatalf("BFF calls = %d, want %d", len(calls), len(cases))
	}
	for i, call := range calls {
		if call.method != http.MethodPost || call.path != cases[i].route {
			t.Fatalf("call %d = %s %s, want POST %s", i, call.method, call.path, cases[i].route)
		}
		if string(call.body) != cases[i].body {
			t.Fatalf("call %d body = %s, want exact %s", i, call.body, cases[i].body)
		}
		if got := call.header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer external-proof" {
			t.Fatalf("call %d authorization = %v", i, got)
		}
		if got := call.header.Values("Idempotency-Key"); len(got) != 1 || got[0] != cases[i].key {
			t.Fatalf("call %d idempotency = %v, want one %s", i, got, cases[i].key)
		}
		if got := call.header.Get("X-Api-Key"); got != "" {
			t.Fatalf("call %d carried provider key %q", i, got)
		}
		if got := call.header.Get("Cookie"); got != "" {
			t.Fatalf("call %d carried cookie %q", i, got)
		}
	}
	forms := ex.snapshot()
	if len(forms) != 1 {
		t.Fatalf("IAM exchanges = %d, want 1", len(forms))
	}
	form := forms[0]
	if len(form) != 5 || form.Get("grant_type") != "urn:uco:oauth:grant-type:external-application" ||
		form.Get("client_id") != "extapp:7" || form.Get("client_secret") != externalClientSecret || form.Get("audience") != "app:2" {
		t.Fatalf("external grant form = %v", form)
	}
	wantScope := "gollm:ConsumeBudgetPool@gollm::budget_pool/demo-pool gollm:InvokeModelDeployment@gollm::model_deployment/demo/*/* gollm:UseModelSet@gollm::model_set/demo-set"
	if form.Get("scope") != wantScope {
		t.Fatalf("scope = %q, want %q", form.Get("scope"), wantScope)
	}
	if form.Get("subject_token") != "" || form.Get("actor_token") != "" || form.Get("actor") != "" {
		t.Fatalf("external grant carried managed exchange fields: %v", form)
	}
	if local.calls != 0 {
		t.Fatalf("local provider calls = %d, want 0", local.calls)
	}
}

func TestTokenGatewayExternalModelsList(t *testing.T) {
	bff := &externalBFFFake{}
	local, ex, s := externalGateway(t, nil, bff)
	w := tgDo(t, s, http.MethodGet, "/v1/models", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"token-gateway/demo-group"`) || !strings.Contains(w.Body.String(), `"display_name":"Demo"`) {
		t.Fatalf("models status=%d body=%s", w.Code, w.Body.String())
	}
	calls := bff.snapshot()
	if len(calls) != 1 || calls[0].method != http.MethodGet || calls[0].path != "/v1/token-gateway/models" {
		t.Fatalf("BFF calls = %+v", calls)
	}
	if got := calls[0].header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer external-proof" {
		t.Fatalf("models authorization = %v", got)
	}
	if got := calls[0].header.Values("Idempotency-Key"); len(got) != 0 {
		t.Fatalf("models read carried idempotency key %v", got)
	}
	if len(ex.snapshot()) != 1 || local.calls != 0 {
		t.Fatalf("IAM=%d local=%d", len(ex.snapshot()), local.calls)
	}
}

func TestTokenGatewayExternalRelaysProtocolErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
			body := fmt.Sprintf(`{"code":%d,"reason":"BUDGET_EXHAUSTED","error":"denied"}`, status)
			bff := &externalBFFFake{status: status, body: body}
			local, _, s := externalGateway(t, nil, bff)
			w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","messages":[]}`, map[string]string{"Idempotency-Key": "same-key"})
			if w.Code != status || w.Body.String() != body {
				t.Fatalf("status=%d body=%s, want %d %s", w.Code, w.Body.String(), status, body)
			}
			if got := w.Header().Get("X-Adapter-Tag"); got != "" {
				t.Fatalf("error reply carried success-only header %q", got)
			}
			if local.calls != 0 {
				t.Fatalf("local provider calls = %d on %d", local.calls, status)
			}
		})
	}
}

func TestTokenGatewayExternalRefusesBFFRedirects(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
			var followed atomic.Int64
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				followed.Add(1)
				fmt.Fprint(w, `{"id":"redirected"}`)
			}))
			t.Cleanup(target.Close)
			fresh(t)
			local := &fake{t: t, ctype: "application/json", reply: `{}`}
			setup(t, provider.Chat, local)
			iamURL, _ := startExternalIAM(t, nil)
			bff := &externalBFFFake{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bff.mu.Lock()
				bff.calls = append(bff.calls, externalHTTPCall{method: r.Method, path: r.URL.RequestURI(), header: r.Header.Clone()})
				bff.mu.Unlock()
				w.Header().Set("Location", target.URL)
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)
			writeExternalTGConfig(t, iamURL, srv.URL, externalConfigScopes)
			s := tgServer(t)
			w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","messages":[]}`, nil)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("redirect status = %d, want 503", w.Code)
			}
			if followed.Load() != 0 || len(bff.snapshot()) != 1 || local.calls != 0 {
				t.Fatalf("followed=%d bff=%d local=%d", followed.Load(), len(bff.snapshot()), local.calls)
			}
		})
	}
}

func TestTokenGatewayExternalRefusesIAMRedirects(t *testing.T) {
	var followed atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
		fmt.Fprint(w, `{"access_token":"redirected-proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(target.Close)
	var sourceCalls atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceCalls.Add(1)
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)
	bff := &externalBFFFake{}
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{}`}
	setup(t, provider.Chat, local)
	srv := startExternalBFF(t, bff)
	writeExternalTGConfig(t, source.URL+"/oauth/token", srv.URL, externalConfigScopes)
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","messages":[]}`, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("IAM redirect status = %d, want 503", w.Code)
	}
	if sourceCalls.Load() != 1 || followed.Load() != 0 || len(bff.snapshot()) != 0 || local.calls != 0 {
		t.Fatalf("source=%d followed=%d bff=%d local=%d", sourceCalls.Load(), followed.Load(), len(bff.snapshot()), local.calls)
	}
}

func TestTokenGatewayExternalProofRefreshKeepsKey(t *testing.T) {
	bff := &externalBFFFake{}
	local, ex, s := externalGateway(t, []externalProofReply{{bearer: "proof-one", ttl: 1}, {bearer: "proof-two", ttl: 120}}, bff)
	body := `{"model":"token-gateway/demo-group","messages":[]}`
	for i := 0; i < 2; i++ {
		w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", body, map[string]string{"Idempotency-Key": "stable-key"})
		if w.Code != http.StatusOK {
			t.Fatalf("call %d status = %d", i, w.Code)
		}
	}
	calls := bff.snapshot()
	if len(calls) != 2 || len(ex.snapshot()) != 2 {
		t.Fatalf("BFF=%d IAM=%d, want 2/2", len(calls), len(ex.snapshot()))
	}
	for i, want := range []string{"Bearer proof-one", "Bearer proof-two"} {
		if got := calls[i].header.Values("Authorization"); len(got) != 1 || got[0] != want {
			t.Fatalf("call %d authorization = %v, want %s", i, got, want)
		}
		if got := calls[i].header.Values("Idempotency-Key"); len(got) != 1 || got[0] != "stable-key" {
			t.Fatalf("call %d idempotency = %v", i, got)
		}
	}
	if local.calls != 0 {
		t.Fatalf("local provider calls = %d", local.calls)
	}
}

func TestTokenGatewayExternalProofSingleFlight(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{}`}
	setup(t, provider.Chat, local)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var exchanges atomic.Int64
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		once.Do(func() { close(entered) })
		<-release
		fmt.Fprint(w, `{"access_token":"single-flight-proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(iam.Close)
	bff := &externalBFFFake{}
	origin := startExternalBFF(t, bff).URL
	writeExternalTGConfig(t, iam.URL+"/oauth/token", origin, externalConfigScopes)
	s := tgServer(t)
	const callers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","messages":[]}`, map[string]string{"Idempotency-Key": "same-key"})
			statuses[i] = w.Code
		}()
	}
	close(start)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		wg.Wait()
		t.Fatal("no external IAM exchange started")
	}
	close(release)
	wg.Wait()
	for i, status := range statuses {
		if status != http.StatusOK {
			t.Errorf("caller %d status = %d", i, status)
		}
	}
	if got := exchanges.Load(); got != 1 {
		t.Fatalf("IAM exchanges = %d, want 1", got)
	}
	calls := bff.snapshot()
	if len(calls) != callers {
		t.Fatalf("BFF calls = %d, want %d", len(calls), callers)
	}
	for _, call := range calls {
		if got := call.header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer single-flight-proof" {
			t.Fatalf("authorization = %v", got)
		}
		if got := call.header.Values("Idempotency-Key"); len(got) != 1 || got[0] != "same-key" {
			t.Fatalf("idempotency = %v", got)
		}
	}
	if local.calls != 0 {
		t.Fatalf("local provider calls = %d", local.calls)
	}
}

func TestTokenGatewayExternalStreamFailsBeforeNetwork(t *testing.T) {
	bff := &externalBFFFake{}
	local, ex, s := externalGateway(t, nil, bff)
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","stream":true,"messages":[]}`, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("stream status = %d, want 400", w.Code)
	}
	if len(ex.snapshot()) != 0 || len(bff.snapshot()) != 0 || local.calls != 0 {
		t.Fatalf("stream reached network: IAM=%d BFF=%d local=%d", len(ex.snapshot()), len(bff.snapshot()), local.calls)
	}
	if s.tokenGateway == nil {
		t.Fatal("external client was not configured")
	}
	err := s.tokenGateway.Stream(context.Background(), tokengateway.ModelCall{Protocol: tokengateway.Chat, ModelID: "demo-group", Key: "key"}, func(tokengateway.Frame) error { return nil })
	if !errors.Is(err, tokengateway.ErrStreamUnsupported) {
		t.Fatalf("Stream error = %v, want ErrStreamUnsupported", err)
	}
	if len(ex.snapshot()) != 0 || len(bff.snapshot()) != 0 {
		t.Fatal("direct Stream reached IAM or BFF")
	}
}

func TestTokenGatewayExternalTimeoutNoFallback(t *testing.T) {
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{}`}
	setup(t, provider.Chat, local)
	iamURL, _ := startExternalIAM(t, nil)
	var calls atomic.Int64
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	t.Cleanup(bff.Close)
	writeExternalTGConfig(t, iamURL, bff.URL, externalConfigScopes)
	s := tgServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"token-gateway/demo-group","messages":[]}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code == http.StatusOK || calls.Load() != 1 || local.calls != 0 {
		t.Fatalf("status=%d BFF=%d local=%d", w.Code, calls.Load(), local.calls)
	}
}

func TestTokenGatewayExternalUnsupportedProtocolFailsClosed(t *testing.T) {
	bff := &externalBFFFake{}
	local, ex, s := externalGateway(t, nil, bff)
	w := tgDo(t, s, http.MethodPost, "/v1beta/models/token-gateway%2Fdemo-group:generateContent", `{"contents":[]}`, nil)
	if w.Code == http.StatusOK {
		t.Fatal("unsupported protocol answered 200")
	}
	if len(ex.snapshot()) != 0 || len(bff.snapshot()) != 0 || local.calls != 0 {
		t.Fatalf("unsupported protocol reached network: IAM=%d BFF=%d local=%d", len(ex.snapshot()), len(bff.snapshot()), local.calls)
	}
}

func TestTokenGatewayExternalSecretStatePreserved(t *testing.T) {
	bff := &externalBFFFake{}
	local, _, s := externalGateway(t, []externalProofReply{{bearer: "external-proof-secret", ttl: 120}}, bff)
	dir := settings.Dir()
	for _, name := range []string{"providers.json.bak", "logins.json.bak", "caller-keys.json.bak", "usage.jsonl.bak"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("backup-sentinel\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), []byte("{\"sentinel\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := map[string][]byte{}
	modes := map[string]os.FileMode{}
	for _, name := range []string{"providers.json", "logins.json", "caller-keys.json", "usage.jsonl", "providers.json.bak", "logins.json.bak", "caller-keys.json.bak", "usage.jsonl.bak"} {
		path := filepath.Join(dir, name)
		if b, err := os.ReadFile(path); err == nil {
			before[name] = b
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			modes[name] = info.Mode()
		}
	}
	w := tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"token-gateway/demo-group","messages":[]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("external status = %d", w.Code)
	}
	for name, was := range before {
		path := filepath.Join(dir, name)
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if name == "usage.jsonl" {
			if !strings.HasPrefix(string(got), string(was)) {
				t.Fatal("usage.jsonl lost existing local history")
			}
		} else if string(got) != string(was) {
			t.Fatalf("%s changed across external call", name)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != modes[name] {
			t.Fatalf("%s mode changed from %v to %v", name, modes[name], info.Mode())
		}
		if strings.Contains(string(got), externalClientSecret) || strings.Contains(string(got), "external-proof-secret") {
			t.Fatalf("%s holds the external secret or proof", name)
		}
	}
	for _, call := range bff.snapshot() {
		if strings.Contains(string(call.body), externalClientSecret) || strings.Contains(string(call.body), "external-proof-secret") {
			t.Fatal("BFF body holds an IAM secret or proof")
		}
		for name, values := range call.header {
			joined := strings.Join(values, ",")
			if name != "Authorization" && strings.Contains(joined, "external-proof-secret") {
				t.Fatalf("%s holds a second proof", name)
			}
			if strings.Contains(joined, externalClientSecret) {
				t.Fatalf("%s holds the IAM secret", name)
			}
		}
	}
	w = tgDo(t, s, http.MethodPost, "/v1/chat/completions", `{"model":"fake/m1","messages":[]}`, nil)
	if w.Code != http.StatusOK || local.calls != 1 {
		t.Fatalf("ordinary local status=%d calls=%d", w.Code, local.calls)
	}
	if got := local.head.Get("Authorization"); got != "Bearer k" {
		t.Fatalf("local provider authorization = %q, want only its own key", got)
	}
	if got := local.head.Get("Idempotency-Key"); got != "" {
		t.Fatalf("local provider received gateway idempotency key %q", got)
	}
}
