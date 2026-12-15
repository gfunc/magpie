package tokengateway

import (
	"strings"
	"testing"
)

func TestLoadReviewRejectsCaseVariantFields(t *testing.T) {
	managed := `{"mode":"managed","iam_token_url":"https://iam.example/oauth/token","client_id":"sa:1","secret_file":"/run/secrets/sa","audience":"app:2","gollm_grpc_addr":"gollm.example:443"`
	external := `{"mode":"external","iam_token_url":"https://iam.example/oauth/token","client_id":"extapp:7","secret_file":"/run/secrets/ext","audience":"app:2","bff_origin":"https://bff.example","scope":["gollm:UseModelSet@gollm::model_set/demo"]`
	for _, tc := range []struct{ key, base, value string }{
		{"BFF_Origin", managed, `""`},
		{"Scope", managed, `[]`},
		{"Report_Provider_IDs", managed, `[]`},
		{"Gollm_GRPC_Addr", external, `""`},
		{"Mode", managed, `"managed"`},
	} {
		t.Run(tc.key, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.base+`,"`+tc.key+`":`+tc.value+`}`))
			if err == nil || !strings.Contains(err.Error(), `unknown field "`+tc.key+`"`) {
				t.Errorf("Load did not reject %q as an unknown field: %v", tc.key, err)
			}
		})
	}
}

func TestLoadRejectsCrossModeFieldsWhenEmpty(t *testing.T) {
	managed := `{"mode":"managed","iam_token_url":"https://iam.example/oauth/token","client_id":"sa:1","secret_file":"/run/secrets/sa","audience":"app:2","gollm_grpc_addr":"gollm.example:443"`
	external := `{"mode":"external","iam_token_url":"https://iam.example/oauth/token","client_id":"extapp:7","secret_file":"/run/secrets/ext","audience":"app:2","bff_origin":"https://bff.example","scope":["gollm:UseModelSet@gollm::model_set/demo"]`
	cases := map[string]string{
		"managed empty bff origin":       managed + `,"bff_origin":""}`,
		"managed empty scope":            managed + `,"scope":[]}`,
		"managed empty report providers": managed + `,"report_provider_ids":[]}`,
		"external empty gollm address":   external + `,"gollm_grpc_addr":""}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatal("Load accepted a cross-mode field that was present but empty")
			}
		})
	}
}

func TestCanonicalExternalScopeRejectsControlBytes(t *testing.T) {
	for _, bad := range []string{"\x00", "\x01", "\x0b", "\x1f", "\x7f"} {
		t.Run(string([]byte{bad[0]}), func(t *testing.T) {
			scope := []string{"gollm:UseModelSet@gollm::model_set/inv" + bad}
			if _, err := canonicalExternalScopes(scope); err == nil {
				t.Fatalf("canonicalExternalScopes accepted control byte %x", bad[0])
			}
		})
	}
}

func TestCanonicalExternalScopeAllowsReporting(t *testing.T) {
	scope := []string{
		"gollm:ReportUsageEvent@gollm::invocation/inv_magpie_0123456789abcdef0123456789abcdef",
		"gollm:ReportCostEvent@gollm::invocation/inv_magpie_0123456789abcdef0123456789abcdef",
		"gollm:ViewInvocation@gollm::invocation/inv_magpie_0123456789abcdef0123456789abcdef",
		"gollm:CorrectCostEvent@gollm::invocation/inv_magpie_0123456789abcdef0123456789abcdef",
		"gollm:ReconcileInvocation@gollm::invocation/inv_magpie_0123456789abcdef0123456789abcdef",
		"gollm:ReconcileBudgetPool@gollm::budget_pool/demo-pool",
	}
	if _, err := canonicalExternalScopes(scope); err != nil {
		t.Fatalf("canonicalExternalScopes rejected reporting permissions: %v", err)
	}
}
