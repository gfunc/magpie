package tokengateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func directExternalConfig(iamURL, bffURL, secret string) ExternalConfig {
	return ExternalConfig{
		IAMTokenURL: iamURL,
		ClientID:    "extapp:7",
		SecretFile:  secret,
		Audience:    "app:2",
		BFFOrigin:   bffURL,
		Scope: []string{
			"gollm:UseModelSet@gollm::model_set/demo-set",
			"gollm:ConsumeBudgetPool@gollm::budget_pool/demo-pool",
			"gollm:InvokeModelDeployment@gollm::model_deployment/demo/*/*",
		},
	}
}

func TestExternalListPort(t *testing.T) {
	var iamCalls atomic.Int64
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		iamCalls.Add(1)
		fmt.Fprint(w, `{"access_token":"proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(iam.Close)
	var keyHeaders atomic.Int64
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") != "" {
			keyHeaders.Add(1)
		}
		fmt.Fprint(w, `{"models":[{"model_id":"demo-group","display_name":"Demo","description":"Demo group","status":"MODEL_STATUS_ACTIVE"}],"next_page_token":"next"}`)
	}))
	t.Cleanup(bff.Close)
	cfg := directExternalConfig(iam.URL+"/oauth/token", bff.URL, secretFile(t, 0o600))
	client, closeFn, err := DialExternal(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	page, err := client.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if page.NextPageToken != "next" || len(page.Models) != 1 {
		t.Fatalf("page = %+v", page)
	}
	model := page.Models[0]
	if model.ModelID != "demo-group" || model.DisplayName != "Demo" || model.Description != "Demo group" || model.Status != "MODEL_STATUS_ACTIVE" {
		t.Fatalf("model = %+v", model)
	}
	if iamCalls.Load() != 1 || keyHeaders.Load() != 0 {
		t.Fatalf("IAM=%d read keys=%d", iamCalls.Load(), keyHeaders.Load())
	}
}

func TestExternalValidationBeforeNetwork(t *testing.T) {
	var calls atomic.Int64
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	t.Cleanup(iam.Close)
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	t.Cleanup(bff.Close)
	cfg := directExternalConfig(iam.URL+"/oauth/token", bff.URL, secretFile(t, 0o600))
	client, closeFn, err := DialExternal(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	if _, err := client.Unary(context.Background(), ModelCall{Protocol: Protocol("gemini"), ModelID: "demo", Key: "key"}); !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("protocol error = %v", err)
	}
	if _, err := client.Unary(context.Background(), ModelCall{Protocol: Chat, ModelID: "token-gateway/demo", Key: "key"}); err == nil {
		t.Fatal("Unary accepted a prefixed model id")
	}
	if _, err := client.Unary(context.Background(), ModelCall{Protocol: Chat, ModelID: "demo", Key: "bad\nkey"}); err == nil {
		t.Fatal("Unary accepted an invalid key")
	}
	if err := client.Stream(context.Background(), ModelCall{Protocol: Embeddings, ModelID: "demo", Key: "key"}, func(Frame) error { return nil }); !errors.Is(err, ErrStreamUnsupported) {
		t.Fatalf("Stream error = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("validation made %d network calls", calls.Load())
	}
}

func TestExternalListRefusal(t *testing.T) {
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(iam.Close)
	const body = `{"code":403,"reason":"PERMISSION_DENIED","error":"denied"}`
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(bff.Close)
	cfg := directExternalConfig(iam.URL+"/oauth/token", bff.URL, secretFile(t, 0o600))
	client, closeFn, err := DialExternal(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	_, err = client.List(context.Background())
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusForbidden || refusal.Message != body {
		t.Fatalf("List error = %#v", err)
	}
}

func TestTokenGatewayExternalStreamWireFailures(t *testing.T) {
	const delta = `{"id":"reply","choices":[]}`
	for _, tc := range []struct {
		name, contentType, body string
		status, wantStatus      int
		wantFrames              int
		wantReason              string
	}{
		{"refusal", "application/json", ` {"error":{"code":"BUDGET_EXHAUSTED","message":"denied"}} `, 403, 403, 0, "BUDGET_EXHAUSTED"},
		{"not-sse", "application/json", `{"text":"private-upstream-diagnostic"}`, 200, 502, 0, "UPSTREAM_ERROR"},
		{"not-an-object", "text/event-stream", "data: []\r\n\r\n", 200, 502, 0, "UPSTREAM_ERROR"},
		{"incomplete-first", "text/event-stream", "data: " + delta + "\r\n", 200, 502, 0, "UPSTREAM_ERROR"},
		{"incomplete-final", "text/event-stream", "data: " + delta + "\r\n\r\ndata: [DONE]\r\n\r", 200, 0, 2, "UPSTREAM_ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var iamCalls atomic.Int64
			iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				iamCalls.Add(1)
				fmt.Fprint(w, `{"access_token":"proof","token_type":"Bearer","expires_in":120}`)
			}))
			t.Cleanup(iam.Close)
			bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(bff.Close)
			client, closeFn, err := DialExternal(context.Background(), directExternalConfig(iam.URL+"/oauth/token", bff.URL, secretFile(t, 0o600)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeFn() })
			var frames []Frame
			call := ModelCall{Protocol: Chat, ModelID: "demo-group", Key: "stream-key", Body: []byte(`{"stream":true}`)}
			err = client.Stream(context.Background(), call, func(f Frame) error { frames = append(frames, f); return nil })
			if len(frames) != tc.wantFrames || iamCalls.Load() != 1 {
				t.Fatalf("got %d frames and %d exchanges, want %d frames and one exchange", len(frames), iamCalls.Load(), tc.wantFrames)
			}
			if tc.wantStatus != 0 {
				assertPortRefusal(t, err, tc.wantStatus, tc.wantReason)
				if tc.name == "refusal" && err.(*Refusal).Message != tc.body {
					t.Fatalf("refusal body = %q, want %q", err.(*Refusal).Message, tc.body)
				}
			} else if err != nil || frames[1].Kind != FrameError || frames[1].Failure != tc.wantReason {
				t.Fatalf("partial stream returned frames=%+v, %v", frames, err)
			}
		})
	}
}
