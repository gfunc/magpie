package tokengateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestProofRefusesCredentialRedirects(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
			var followed, leaked atomic.Int64
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				followed.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read redirected body: %v", err)
					return
				}
				if strings.Contains(string(body), "client_secret=sa-secret-value") {
					leaked.Add(1)
				}
				fmt.Fprint(w, `{"access_token":"redirected-proof","token_type":"Bearer","expires_in":120}`)
			}))
			t.Cleanup(target.Close)
			location := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)
			src := newSAProofSource(testConfig(srv.URL+"/oauth/token", secretFile(t, 0o600)), srv.Client())
			_, err := src.Proof(context.Background())
			if leaked.Load() != 0 {
				t.Fatalf("%d redirect re-sent the SA secret to another host", status)
			}
			if followed.Load() != 0 {
				t.Fatalf("%d redirect reached another host", status)
			}
			if err == nil {
				t.Fatalf("%d redirect was accepted as a proof reply", status)
			}
		})
	}
}

func TestProofValidatesTokenReply(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		valid bool
	}{
		{name: "Bearer at contract maximum", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":120}`, valid: true},
		{name: "OAuth token type is case insensitive", body: `{"access_token":"proof-abc","token_type":"bearer","expires_in":120}`, valid: true},
		{name: "wrong token type", body: `{"access_token":"proof-abc","token_type":"MAC","expires_in":120}`},
		{name: "missing token type", body: `{"access_token":"proof-abc","expires_in":120}`},
		{name: "empty access token", body: `{"access_token":"","token_type":"Bearer","expires_in":120}`},
		{name: "zero lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":0}`},
		{name: "negative lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":-1}`},
		{name: "above contract maximum", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":121}`},
		{name: "fractional lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":1.5}`},
		{name: "float lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":120.0}`},
		{name: "boolean lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":true}`},
		{name: "string lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":"120"}`},
		{name: "overflowing lifetime", body: `{"access_token":"proof-abc","token_type":"Bearer","expires_in":9223372036854775808}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tt.body)
			}))
			t.Cleanup(srv.Close)
			src := newSAProofSource(testConfig(srv.URL, secretFile(t, 0o600)), srv.Client())
			p, err := src.Proof(context.Background())
			if !tt.valid {
				if err == nil {
					t.Fatal("Proof accepted an invalid token reply")
				}
				return
			}
			if err != nil {
				t.Fatalf("Proof refused a valid token reply: %v", err)
			}
			if p.Bearer != "proof-abc" {
				t.Fatalf("proof bearer = %q, want proof-abc", p.Bearer)
			}
		})
	}
}

func TestProofSingleFlightColdCache(t *testing.T) {
	testProofSingleFlight(t, false)
}

func TestProofSingleFlightNearExpiry(t *testing.T) {
	testProofSingleFlight(t, true)
}

func testProofSingleFlight(t *testing.T, nearExpiry bool) {
	t.Helper()
	const callers = 16
	var calls atomic.Int64
	var storm atomic.Bool
	first := make(chan struct{})
	var firstOnce sync.Once
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !storm.Load() {
			fmt.Fprint(w, `{"access_token":"proof-old","token_type":"Bearer","expires_in":1}`)
			return
		}
		n := calls.Add(1)
		firstOnce.Do(func() { close(first) })
		<-release
		fmt.Fprintf(w, `{"access_token":"proof-%d","token_type":"Bearer","expires_in":120}`, n)
	}))
	t.Cleanup(srv.Close)
	src := newSAProofSource(testConfig(srv.URL, secretFile(t, 0o600)), srv.Client())
	if nearExpiry {
		if _, err := src.Proof(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	storm.Store(true)
	results := make([]Proof, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = src.Proof(context.Background())
		}()
	}
	close(start)
	<-first
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: %v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("IAM exchanges = %d, want 1", got)
	}
	for i := 1; i < len(results); i++ {
		if results[i].Bearer != results[0].Bearer {
			t.Errorf("caller %d proof = %q, caller 0 proof = %q", i, results[i].Bearer, results[0].Bearer)
		}
	}
	cached, err := src.Proof(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cached.Bearer != results[0].Bearer {
		t.Errorf("cached proof = %q, want %q", cached.Bearer, results[0].Bearer)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("IAM exchanges after cached read = %d, want 1", got)
	}
}
