package tokengateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tg.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const validConfig = `{
	"mode": "managed",
	"iam_token_url": "https://iam.example/oauth/token",
	"client_id": "sa:1",
	"secret_file": "/run/secrets/sa",
	"audience": "app:2",
	"gollm_grpc_addr": "gollm.example:443"
}`

func TestLoadManagedConfig(t *testing.T) {
	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "managed" || cfg.ClientID != "sa:1" || cfg.Audience != "app:2" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadRejectsBadConfig(t *testing.T) {
	cases := map[string]string{
		"unknown mode":      `{"mode":"external","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443"}`,
		"unknown field":     `{"mode":"managed","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443","surprise":1}`,
		"external field":    `{"mode":"managed","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443","bff_origin":"https://b"}`,
		"missing client":    `{"mode":"managed","iam_token_url":"https://i/x","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443"}`,
		"bad audience":      `{"mode":"managed","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"gollm","gollm_grpc_addr":"g:443"}`,
		"zero audience":     `{"mode":"managed","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:0","gollm_grpc_addr":"g:443"}`,
		"url userinfo":      `{"mode":"managed","iam_token_url":"https://u:p@i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443"}`,
		"url query":         `{"mode":"managed","iam_token_url":"https://i/x?a=1","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443"}`,
		"url fragment":      `{"mode":"managed","iam_token_url":"https://i/x#f","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443"}`,
		"insecure public":   `{"mode":"managed","iam_token_url":"http://iam.example/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"g:443"}`,
		"insecure grpc pub": `{"mode":"managed","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"http://gollm.example:80"}`,
		"missing grpc":      `{"mode":"managed","iam_token_url":"https://i/x","client_id":"sa:1","secret_file":"/s","audience":"app:2"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatalf("Load accepted %s", name)
			}
		})
	}
}

func TestLoadAllowsPrivatePlaintext(t *testing.T) {
	for _, addr := range []string{"http://127.0.0.1:8080", "http://localhost:8080", "http://10.0.0.5:8080", "http://192.168.1.5:8080"} {
		cfg, err := Load(writeConfig(t, `{"mode":"managed","iam_token_url":"`+addr+`/oauth/token","client_id":"sa:1","secret_file":"/s","audience":"app:2","gollm_grpc_addr":"`+addr+`"}`))
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		if _, plaintext, err := grpcTarget(cfg.GollmGRPCAddr); err != nil || !plaintext {
			t.Fatalf("%s: plaintext=%v err=%v", addr, plaintext, err)
		}
	}
}

func TestLoadFromEnvOffByDefault(t *testing.T) {
	t.Setenv(ConfigEnv, "")
	_, ok, err := LoadFromEnv()
	if ok || err != nil {
		t.Fatalf("ok=%v err=%v, want off with no error", ok, err)
	}
}

func TestTarget(t *testing.T) {
	cases := map[string]bool{
		"token-gateway/demo-group": true,
		"token-gateway/a.b-c":      true,
		"token-gateway/":           false,
		"token-gateway/a/b":        false,
		"token-gateway/has space":  false,
		"fake/m1":                  false,
		"token-gateway/x":          true,
	}
	for model, want := range cases {
		if _, ok := Target(model); ok != want {
			t.Fatalf("Target(%q) ok=%v, want %v", model, ok, want)
		}
	}
	if id, _ := Target("token-gateway/demo-group"); id != "demo-group" {
		t.Fatalf("id = %q", id)
	}
	long := "token-gateway/" + strings.Repeat("a", 127)
	if _, ok := Target(long); ok {
		t.Fatal("Target accepted an over-long id")
	}
	if _, ok := Target("token-gateway/" + strings.Repeat("a", 126)); !ok {
		t.Fatal("Target refused a 126-byte id")
	}
}

func TestValidKey(t *testing.T) {
	if !ValidKey("key-123") || ValidKey("") || ValidKey("bad\nkey") {
		t.Fatal("ValidKey boundary wrong")
	}
}
