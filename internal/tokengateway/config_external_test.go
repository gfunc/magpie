package tokengateway

import (
	"strings"
	"testing"
)

const validExternalConfig = `{
	"mode": "external",
	"iam_token_url": "https://iam.example/oauth/token",
	"client_id": "extapp:7",
	"secret_file": "/run/secrets/extapp",
	"audience": "app:2",
	"bff_origin": "https://bff.example",
	"scope": [
		"gollm:UseModelSet@gollm::model_set/demo-set",
		"gollm:InvokeModelDeployment@gollm::model_deployment/demo/*/*",
		"gollm:ConsumeBudgetPool@gollm::budget_pool/demo-pool"
	]
}`

func TestLoadExternalConfig(t *testing.T) {
	cfg, err := Load(writeConfig(t, validExternalConfig))
	if err != nil {
		t.Fatalf("Load external config: %v", err)
	}
	if cfg.Mode != "external" || cfg.ClientID != "extapp:7" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadExternalRejectsBadConfig(t *testing.T) {
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = `"gollm:UseModelSet@gollm::model_set/set-` + string(rune('a'+i)) + `"`
	}
	cases := map[string]string{
		"missing bff":        `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"managed client":     `{"mode":"external","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"managed field":      `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","gollm_grpc_addr":"g:443","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"insecure public":    `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"http://bff.example","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"bff userinfo":       `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://u:p@b","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"bff query":          `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b?q=1","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"bff fragment":       `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b#f","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"bff path":           `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b/other","scope":["gollm:UseModelSet@gollm::model_set/s"]}`,
		"missing scope":      `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b"}`,
		"empty scope":        `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":[]}`,
		"duplicate scope":    `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:UseModelSet@gollm::model_set/s","gollm:UseModelSet@gollm::model_set/s"]}`,
		"wildcard action":    `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:*@gollm::model_set/s"]}`,
		"catch all resource": `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:UseModelSet@*"]}`,
		"wrong resource":     `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:UseModelSet@gollm::budget_pool/s"]}`,
		"short deployment":   `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:InvokeModelDeployment@gollm::model_deployment/demo/*"]}`,
		"embedded glob":      `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:UseModelSet@gollm::model_set/de*mo"]}`,
		"supplier cost read": `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:ViewSupplierCost@gollm::invocation/i"]}`,
		"cosmetic tenant":    `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":["gollm:UseModelSet@gollm:tenant:model_set/s"]}`,
		"too many scopes":    `{"mode":"external","iam_token_url":"https://i/x","client_id":"extapp:7","secret_file":"/s","audience":"app:2","bff_origin":"https://b","scope":[` + strings.Join(tooMany, ",") + `]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatalf("Load accepted %s", name)
			}
		})
	}
}

func TestLoadExternalAllowsOwnedTestPlaintext(t *testing.T) {
	body := strings.Replace(validExternalConfig, "https://bff.example", "http://127.0.0.1:8080", 1)
	body = strings.Replace(body, "https://iam.example", "http://localhost:8080", 1)
	if _, err := Load(writeConfig(t, body)); err != nil {
		t.Fatalf("Load owned test HTTP: %v", err)
	}
}
