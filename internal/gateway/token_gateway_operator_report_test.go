package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
)

type operatorReportCase struct {
	name            string
	secret          int
	admin           string
	remote          bool
	wantStatus      int
	wantCorrelation bool
}

func operatorReportCases() []operatorReportCase {
	return []operatorReportCase{
		{name: "admin_any_remote", secret: 1, admin: access.AdminAny, remote: true, wantStatus: http.StatusOK, wantCorrelation: true},
		{name: "ordinary_keyed_remote", secret: 0, remote: true, wantStatus: http.StatusOK},
		{name: "admin_local_remote", secret: 2, admin: access.AdminLocal, remote: true, wantStatus: http.StatusOK},
		{name: "unkeyed_remote", secret: -1, remote: true, wantStatus: http.StatusUnauthorized},
		{name: "unkeyed_local_operator", secret: -1, wantStatus: http.StatusOK, wantCorrelation: true},
	}
}

func operatorReportServer(t *testing.T, tc operatorReportCase) (*Server, []string) {
	t.Helper()
	keys, secrets := newCaller(t, "ordinary", "operator", "local only")
	if tc.admin != "" {
		if _, err := access.Update("admin-key", access.Change{Key: keys[tc.secret].ID, Admin: tc.admin}); err != nil {
			t.Fatal(err)
		}
	}
	return tgServer(t), secrets
}

func operatorReportDo(t *testing.T, s *Server, tc operatorReportCase, secrets []string, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Host = "127.0.0.1:3425"
	r.RemoteAddr = "127.0.0.1:44321"
	if tc.remote {
		r.RemoteAddr = "192.0.2.10:44321"
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(reportOperationHeader, "client-operation-must-not-escape")
	r.Header.Set(reportUsageHeader, "client-usage-must-not-escape")
	if tc.secret >= 0 {
		r.Header.Set("Authorization", "Bearer "+secrets[tc.secret])
	}
	w := httptest.NewRecorder()
	s.Front().ServeHTTP(w, r)
	return w
}

func checkOperatorCorrelation(t *testing.T, w *httptest.ResponseRecorder, tc operatorReportCase, calls int, openID string) {
	t.Helper()
	if w.Code != tc.wantStatus {
		t.Fatalf("status=%d body=%s, want %d", w.Code, w.Body.String(), tc.wantStatus)
	}
	operation, usage := w.Header().Get(reportOperationHeader), w.Header().Get(reportUsageHeader)
	if !tc.wantCorrelation {
		if operation != "" || usage != "" {
			t.Fatalf("ordinary caller received correlation operation=%q usage=%q", operation, usage)
		}
		return
	}
	if len(operation) != 32 || strings.ToLower(operation) != operation || usage != "ue_1" {
		t.Fatalf("operator correlation operation=%q usage=%q", operation, usage)
	}
	if openID != "inv_magpie_"+operation {
		t.Fatalf("operator operation=%q does not match Invocation %q", operation, openID)
	}
	if calls != 2 {
		t.Fatalf("reports=%d, want one open and one usage", calls)
	}
}

func TestTokenGatewayOperatorFreeCorrelation(t *testing.T) {
	for _, tc := range operatorReportCases() {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
			setup(t, provider.Anthropic, local)
			iamURL, _ := startIAM(t, "proof-abc")
			g := &fakeGollm{}
			writeTGConfig(t, iamURL, startGollm(t, g))
			s, secrets := operatorReportServer(t, tc)
			w := operatorReportDo(t, s, tc, secrets, "/v1/messages/count_tokens", `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hello"}],"max_tokens":8}`)
			calls := g.snapshot()
			openID := ""
			if len(calls) != 0 {
				openID = calls[0].request.(*gollmv1.CreateInvocationRequest).GetId()
			}
			checkOperatorCorrelation(t, w, tc, len(calls), openID)
			if tc.wantStatus == http.StatusOK && len(calls) != 2 || tc.wantStatus != http.StatusOK && len(calls) != 0 {
				t.Fatalf("gollm calls=%d after HTTP %d", len(calls), w.Code)
			}
			if local.calls != 0 {
				t.Fatalf("free internal reached vendor %d times", local.calls)
			}
		})
	}
}

func TestTokenGatewayOperatorTrackedCorrelation(t *testing.T) {
	for _, tc := range operatorReportCases() {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			local := &fake{t: t, ctype: "application/json", reply: `{"id":"local","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1}}`}
			setup(t, provider.Chat, local)
			bff := &externalReportBFF{}
			s := reportReviewServer(t, bff, "fake")
			keys, secrets := newCaller(t, "ordinary", "operator", "local only")
			if tc.admin != "" {
				if _, err := access.Update("admin-key", access.Change{Key: keys[tc.secret].ID, Admin: tc.admin}); err != nil {
					t.Fatal(err)
				}
			}
			w := operatorReportDo(t, s, tc, secrets, "/v1/chat/completions", `{"model":"fake/m1","messages":[]}`)
			calls := bff.snapshot()
			openID := ""
			if len(calls) != 0 {
				var open map[string]any
				if err := json.Unmarshal(calls[0].body, &open); err != nil {
					t.Fatal(err)
				}
				openID, _ = open["id"].(string)
			}
			checkOperatorCorrelation(t, w, tc, len(calls), openID)
			if tc.wantStatus == http.StatusOK && len(calls) != 2 || tc.wantStatus != http.StatusOK && len(calls) != 0 {
				t.Fatalf("BFF calls=%d after HTTP %d", len(calls), w.Code)
			}
			if tc.wantStatus == http.StatusOK && local.calls != 1 || tc.wantStatus != http.StatusOK && local.calls != 0 {
				t.Fatalf("vendor calls=%d after HTTP %d", local.calls, w.Code)
			}
			if local.head.Get(reportOperationHeader) != "" || local.head.Get(reportUsageHeader) != "" || local.head.Get("Idempotency-Key") != "" {
				t.Fatal("vendor received reporting correlation")
			}
		})
	}
}
