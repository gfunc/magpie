package tokengateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func secretFile(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sa-secret")
	if err := os.WriteFile(path, []byte("sa-secret-value\n"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func iamServer(t *testing.T, proof string, ttl int64, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		r.ParseForm()
		if r.PostForm.Get("grant_type") != tokenExchangeGrant ||
			r.PostForm.Get("client_id") != "sa:1" ||
			r.PostForm.Get("client_secret") != "sa-secret-value" ||
			r.PostForm.Get("audience") != "app:2" {
			t.Errorf("exchange form = %v", r.PostForm)
		}
		if r.PostForm.Get("subject_token") != "" || r.PostForm.Get("scope") != "" || r.PostForm.Get("actor") != "" {
			t.Errorf("direct-machine exchange carried subject/scope/actor: %v", r.PostForm)
		}
		fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":%d}`, proof, ttl)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testConfig(iamURL, secret string) Config {
	return Config{Mode: "managed", IAMTokenURL: iamURL, ClientID: "sa:1", SecretFile: secret, Audience: "app:2", GollmGRPCAddr: "http://127.0.0.1:1"}
}

func TestProofExchangeAndCache(t *testing.T) {
	var calls atomic.Int64
	srv := iamServer(t, "proof-abc", 120, &calls)
	src := newSAProofSource(testConfig(srv.URL+"/oauth/token", secretFile(t, 0o600)), srv.Client())
	p1, err := src.Proof(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p1.Bearer != "proof-abc" || p1.ExpiresAt.Before(time.Now()) {
		t.Fatalf("proof = %+v", p1)
	}
	if _, err := src.Proof(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("exchanges = %d, want 1 (cached within TTL)", calls.Load())
	}
}

func TestProofRefreshesNearExpiry(t *testing.T) {
	var calls atomic.Int64
	srv := iamServer(t, "proof-abc", 1, &calls)
	src := newSAProofSource(testConfig(srv.URL+"/oauth/token", secretFile(t, 0o600)), srv.Client())
	if _, err := src.Proof(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Proof(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("exchanges = %d, want 2 (a 1s proof is inside the refresh margin)", calls.Load())
	}
}

func TestProofFailsClosedOnRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"invalid_client"}`)
	}))
	t.Cleanup(srv.Close)
	src := newSAProofSource(testConfig(srv.URL, secretFile(t, 0o600)), srv.Client())
	if _, err := src.Proof(context.Background()); err == nil {
		t.Fatal("Proof accepted a 401 exchange")
	}
}

func TestProofRefusesWorldReadableSecret(t *testing.T) {
	var calls atomic.Int64
	srv := iamServer(t, "proof-abc", 120, &calls)
	src := newSAProofSource(testConfig(srv.URL+"/oauth/token", secretFile(t, 0o644)), srv.Client())
	if _, err := src.Proof(context.Background()); err == nil {
		t.Fatal("Proof read a group/other-readable secret")
	}
	if calls.Load() != 0 {
		t.Fatalf("exchanges = %d, want 0 before the secret is refused", calls.Load())
	}
}
