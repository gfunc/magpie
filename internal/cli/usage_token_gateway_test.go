package cli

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

	"github.com/yetone/magpie/internal/testenv"
)

type cliReportCall struct {
	method string
	path   string
	header http.Header
	body   []byte
}

type cliReportPeer struct {
	mu    sync.Mutex
	calls []cliReportCall
}

func (p *cliReportPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	p.calls = append(p.calls, cliReportCall{method: r.Method, path: r.URL.RequestURI(), header: r.Header.Clone(), body: body})
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/usage-events"):
		fmt.Fprint(w, `{"event":{"id":"ue_1"},"duplicate":true}`)
	case strings.HasSuffix(r.URL.Path, "/cost-events"):
		fmt.Fprint(w, `{"event":{"id":"ce_1"},"duplicate":false}`)
	case strings.HasSuffix(r.URL.Path, "/late-events"):
		fmt.Fprint(w, `{"event":{"id":"ce_late_1"},"duplicate":false,"counter_state":"pending"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (p *cliReportPeer) snapshot() []cliReportCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]cliReportCall(nil), p.calls...)
}

func writeCLIReportConfig(t *testing.T) *cliReportPeer {
	t.Helper()
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"cli-proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(iam.Close)
	peer := &cliReportPeer{}
	bff := httptest.NewServer(peer)
	t.Cleanup(bff.Close)
	dir := testenv.TempDir(t)
	secret := filepath.Join(dir, "external-secret")
	if err := os.WriteFile(secret, []byte("cli-external-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"mode": "external", "iam_token_url": iam.URL + "/oauth/token", "client_id": "extapp:7", "secret_file": secret,
		"audience": "app:2", "bff_origin": bff.URL,
		"scope": []string{
			"gollm:ReportUsageEvent@gollm::invocation/*",
			"gollm:ReportCostEvent@gollm::invocation/*",
		},
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "token-gateway.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_TOKEN_GATEWAY_CONFIG_FILE", path)
	return peer
}

const cliOperationID = "0123456789abcdef0123456789abcdef"
const cliInvocationID = "inv_magpie_0123456789abcdef0123456789abcdef"

func cliMoney(amount string) map[string]any {
	return map[string]any{
		"original_amount": amount, "original_currency": "CNY", "reporting_amount": amount,
		"reporting_currency": "CNY", "fx_rate": "1.000", "fx_source": "receipt-test", "fx_at": "2026-12-15T04:00:00Z",
	}
}

func cliActual(kind string) map[string]any {
	actual := map[string]any{
		"usage_event_id": "ue_1", "provider_cost": cliMoney("1.500"), "tenant_charge": cliMoney("2.000"),
		"provider_rate_card_id": "provider-card", "tenant_rate_card_id": "tenant-card", "channel_multiplier": "1.250",
		"provenance": "COST_PROVENANCE_RECEIPT_ACTUAL",
	}
	if kind == "late_actual" {
		actual["budget_pool_id"] = "pool-1"
	}
	return map[string]any{"kind": kind, "operation_id": cliOperationID, "invocation_id": cliInvocationID, "actual": actual}
}

func cliUsage() map[string]any {
	return map[string]any{
		"kind": "usage_only", "operation_id": cliOperationID, "invocation_id": cliInvocationID,
		"usage": map[string]any{
			"occurred_at": "2026-12-15T04:01:00Z", "outcome": "REQUEST_OUTCOME_SUCCESS",
			"quantities": []map[string]any{{"kind": "input", "unit": "tokens", "value": "11"}, {"kind": "output", "unit": "tokens", "value": "7"}},
			"receipt_id": "receipt-1", "usage_kind": "USAGE_KIND_MODEL", "provenance": "USAGE_PROVENANCE_PROVIDER_ACTUAL",
		},
	}
}

func runCLIReport(t *testing.T, input any) (string, error) {
	t.Helper()
	var raw []byte
	switch value := input.(type) {
	case string:
		raw = []byte(value)
	default:
		var err error
		raw, err = json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
	}
	swapStdin(t, string(raw))
	var out strings.Builder
	err := usageTo(&out, []string{"usage", "report-token-gateway"})
	return out.String(), err
}

func TestUsageReportTokenGatewayImmediateAndLateShareActualKey(t *testing.T) {
	peer := writeCLIReportConfig(t)
	immediate, err := runCLIReport(t, cliActual("immediate_actual"))
	if err != nil || !strings.Contains(immediate, "ce_1") {
		t.Fatalf("immediate output=%q err=%v", immediate, err)
	}
	late, err := runCLIReport(t, cliActual("late_actual"))
	if err != nil || !strings.Contains(late, "ce_late_1") || !strings.Contains(late, "pending") {
		t.Fatalf("late output=%q err=%v", late, err)
	}
	calls := peer.snapshot()
	if len(calls) != 2 {
		t.Fatalf("BFF calls = %d, want immediate and late", len(calls))
	}
	if !strings.HasSuffix(calls[0].path, "/cost-events") || !strings.HasSuffix(calls[1].path, "/late-events") {
		t.Fatalf("actual routes = %s, %s", calls[0].path, calls[1].path)
	}
	firstKey, secondKey := calls[0].header.Get("Idempotency-Key"), calls[1].header.Get("Idempotency-Key")
	if firstKey == "" || firstKey != secondKey {
		t.Fatalf("immediate/late actual keys = %q/%q, want one shared key", firstKey, secondKey)
	}
	for _, call := range calls {
		if got := call.header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer cli-proof" {
			t.Fatalf("actual authorization = %v", got)
		}
		var body map[string]any
		json.Unmarshal(call.body, &body)
		raw := string(call.body)
		for _, want := range []string{`"original_amount":"1.500"`, `"reporting_amount":"2.000"`, `"channel_multiplier":"1.250"`, `"usage_event_id":"ue_1"`} {
			if !strings.Contains(raw, want) {
				t.Fatalf("actual body lacks %s: %s", want, raw)
			}
		}
		for _, forbidden := range []string{"cli-external-secret", "provider_api_key", "authorization", "reporter_principal", "channel_key_fingerprint_snapshot", "raw_receipt"} {
			if strings.Contains(raw, forbidden) {
				t.Fatalf("actual body leaked %s: %s", forbidden, raw)
			}
		}
	}
}

func TestUsageReportTokenGatewayUsageReplayNeedsNoVendor(t *testing.T) {
	peer := writeCLIReportConfig(t)
	input := cliUsage()
	first, err := runCLIReport(t, input)
	if err != nil || !strings.Contains(first, "ue_1") || !strings.Contains(first, "duplicate") {
		t.Fatalf("usage output=%q err=%v", first, err)
	}
	second, err := runCLIReport(t, input)
	if err != nil || !strings.Contains(second, "ue_1") {
		t.Fatalf("original observation resubmission failed with output %q: %v", second, err)
	}
	calls := peer.snapshot()
	if len(calls) != 2 {
		t.Fatalf("usage reports = %d, want two transport attempts of one logical observation", len(calls))
	}
	firstKey, secondKey := calls[0].header.Get("Idempotency-Key"), calls[1].header.Get("Idempotency-Key")
	if firstKey == "" || firstKey != secondKey {
		t.Fatalf("usage replay keys = %q/%q", firstKey, secondKey)
	}
	for _, call := range calls {
		if call.path != "/v1/token-gateway/invocations/"+cliInvocationID+"/usage-events" {
			t.Fatalf("usage path = %q", call.path)
		}
		if !strings.Contains(string(call.body), `"upstream_receipt_id":"receipt-1"`) || !strings.Contains(string(call.body), `"value":"11"`) {
			t.Fatalf("usage body = %s", call.body)
		}
	}
}

func TestUsageReportTokenGatewayReviewExactJSON(t *testing.T) {
	for _, tc := range []struct{ name, old, replacement, unknown string }{
		{"top_level", `"kind":"usage_only"`, `"KIND":"usage_only"`, "KIND"},
		{"case_pair", `"kind":"usage_only"`, `"kind":"late_actual","KIND":"usage_only"`, "KIND"},
		{"usage", `"occurred_at":`, `"Occurred_At":`, "Occurred_At"},
		{"quantity", `"unit":`, `"Unit":`, "Unit"},
		{"actual", `"usage_event_id":`, `"Usage_Event_Id":`, "Usage_Event_Id"},
		{"provider_money", `"fx_rate":`, `"FX_RATE":`, "FX_RATE"},
		{"tenant_money", `"tenant_charge":{"fx_at":`, `"tenant_charge":{"Fx_At":`, "Fx_At"},
		{"exact_duplicate", `"kind":"usage_only"`, `"kind":"late_actual","\u006bind":"usage_only"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := writeCLIReportConfig(t)
			var observation map[string]any
			switch tc.name {
			case "actual", "provider_money", "tenant_money":
				observation = cliActual("immediate_actual")
			default:
				observation = cliUsage()
			}
			raw, err := json.Marshal(observation)
			if err != nil {
				t.Fatal(err)
			}
			input := strings.Replace(string(raw), tc.old, tc.replacement, 1)
			if input == string(raw) {
				t.Fatalf("test did not replace %q", tc.old)
			}
			out, err := runCLIReport(t, input)
			want := `unknown field "` + tc.unknown + `"`
			if tc.unknown == "" {
				want = `duplicate member "kind"`
			}
			if err == nil || !strings.Contains(err.Error(), want) || len(peer.snapshot()) != 0 || out != "" {
				t.Errorf("noncanonical observation: output=%q error=%v BFF=%d; want %q before reporting", out, err, len(peer.snapshot()), want)
			}
		})
	}
}

func TestUsageReportTokenGatewayReviewReceiptEdges(t *testing.T) {
	for _, kind := range []string{"immediate_actual", "late_actual"} {
		t.Run(kind, func(t *testing.T) {
			peer := writeCLIReportConfig(t)
			obs := cliActual(kind)
			actual := obs["actual"].(map[string]any)
			actual["provider_cost"] = cliMoney("0")
			delete(actual, "channel_multiplier")
			out, err := runCLIReport(t, obs)
			calls := peer.snapshot()
			if kind == "late_actual" {
				if err == nil || len(calls) != 0 {
					t.Errorf("zero provider late actual: output=%q error=%v BFF=%d", out, err, len(calls))
				}
				return
			}
			if err != nil || !strings.Contains(out, "ce_1") || len(calls) != 1 || !strings.HasSuffix(calls[0].path, "/cost-events") {
				t.Errorf("tenant-only immediate actual without multiplier: output=%q error=%v BFF=%d", out, err, len(calls))
			}
		})
	}
	peer := writeCLIReportConfig(t)
	obs := cliUsage()
	obs["usage"].(map[string]any)["provenance"] = "USAGE_PROVENANCE_ADJUSTMENT"
	if out, err := runCLIReport(t, obs); err == nil || len(peer.snapshot()) != 0 {
		t.Errorf("adjustment observation: output=%q error=%v BFF=%d; want local refusal", out, err, len(peer.snapshot()))
	}
}

func TestUsageReportTokenGatewayRejectsInvalidInput(t *testing.T) {
	cases := map[string]any{
		"unknown member": func() any {
			value := cliActual("immediate_actual")
			value["unexpected"] = true
			return value
		}(),
		"unknown nested member": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["unexpected"] = true
			return value
		}(),
		"missing operation": func() any {
			value := cliActual("immediate_actual")
			delete(value, "operation_id")
			return value
		}(),
		"wrong invocation": func() any {
			value := cliActual("immediate_actual")
			value["invocation_id"] = "inv_other"
			return value
		}(),
		"missing usage event": func() any {
			value := cliActual("immediate_actual")
			delete(value["actual"].(map[string]any), "usage_event_id")
			return value
		}(),
		"invalid decimal": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["provider_cost"] = cliMoney("not-a-number")
			return value
		}(),
		"provider secret": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["provider_api_key"] = "secret"
			return value
		}(),
		"second authorization": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["authorization"] = "Bearer other"
			return value
		}(),
		"local key fingerprint": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["channel_key_fingerprint_snapshot"] = "fingerprint"
			return value
		}(),
		"server correction field": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["id"] = "server-owned"
			return value
		}(),
		"caller identity": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["reporter_principal"] = "user:local"
			return value
		}(),
		"raw receipt": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["raw_receipt"] = map[string]any{"body": "raw"}
			return value
		}(),
		"immediate pool": func() any {
			value := cliActual("immediate_actual")
			value["actual"].(map[string]any)["budget_pool_id"] = "pool-1"
			return value
		}(),
		"late without pool metadata": cliActual("late_actual"),
		"trailing data":              `{"kind":"usage_only"} {}`,
		"duplicate member":           `{"kind":"usage_only","kind":"late_actual"}`,
		"unknown kind":               `{"kind":"other"}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			peer := writeCLIReportConfig(t)
			out, err := runCLIReport(t, input)
			if name == "late without pool metadata" {
				if err != nil || !strings.Contains(out, "pending") {
					t.Fatalf("late with optional pool output=%q err=%v", out, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("invalid input succeeded with output %q", out)
			}
			if !strings.Contains(err.Error(), "report-token-gateway") {
				t.Fatalf("invalid input error = %q, want the report command context", err)
			}
			if len(peer.snapshot()) != 0 {
				t.Fatalf("invalid input reached BFF: %+v", peer.snapshot())
			}
		})
	}
}
