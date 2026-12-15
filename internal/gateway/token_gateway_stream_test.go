package gateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"github.com/yetone/magpie/internal/usage"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const tgStreamBody = `{"model":"token-gateway/demo-group","stream":true,"input":"hello"}`
const tgStreamPath = "/v1/responses"
const tgStreamBFFPath = "/v1/token-gateway/responses/demo-group:stream"
const tgStreamDelta = `{"type":"response.output_text.delta", "delta":"hello"}`
const tgStreamTerminal = `{"type":"response.completed","response":{"id":"resp_test","usage":{"input_tokens":11,"output_tokens":7}}}`
const tgStreamError = `{"error":{"code":"ENFORCEMENT_UNAVAILABLE","type":"ENFORCEMENT_UNAVAILABLE","message":"settlement failed","status":200}}`

func tgFrame(data string) string { return "data: " + data + "\r\n\r\n" }

type gatewayStreamPeer struct {
	gollmv1.UnimplementedModelProxyServiceServer
	t        *testing.T
	calls    atomic.Int64
	canceled chan struct{}
}

func (p *gatewayStreamPeer) check(modelID, body string, key, bearer []string) string {
	p.calls.Add(1)
	if modelID != "demo-group" || body != tgStreamBody || len(key) != 1 || !slices.Equal(bearer, []string{"Bearer stream-proof"}) {
		p.t.Errorf("upstream received model=%q body=%q key=%q auth=%q", modelID, body, key, bearer)
	}
	if len(key) != 1 {
		return ""
	}
	return key[0]
}

func (p *gatewayStreamPeer) serve(ctx context.Context, key string, send func(gollmv1.StreamItemKind, string) error) error {
	if err := send(gollmv1.StreamItemKind_STREAM_ITEM_KIND_DELTA, tgStreamDelta); err != nil {
		return err
	}
	if key == "cancel-key" {
		<-ctx.Done()
		p.canceled <- struct{}{}
		return ctx.Err()
	}
	if err := send(gollmv1.StreamItemKind_STREAM_ITEM_KIND_TERMINAL, tgStreamTerminal); err != nil {
		return err
	}
	if key == "settlement-key" {
		return send(gollmv1.StreamItemKind_STREAM_ITEM_KIND_ERROR, tgStreamError)
	}
	return nil
}

func (p *gatewayStreamPeer) StreamResponses(req *gollmv1.UnaryRequest, stream grpc.ServerStreamingServer[gollmv1.StreamItem]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	if len(md.Get("x-api-key")) != 0 || len(md.Get("x-local-secret")) != 0 {
		p.t.Error("local headers reached gollm")
	}
	key := p.check(req.GetModelId(), string(req.GetBody()), md.Get("idempotency-key"), md.Get("authorization"))
	if key == "deny-key" {
		st, err := status.New(codes.PermissionDenied, "").WithDetails(&errdetails.ErrorInfo{Domain: "gollm", Reason: "BUDGET_EXHAUSTED"})
		if err != nil {
			return err
		}
		return st.Err()
	}
	return p.serve(stream.Context(), key, func(kind gollmv1.StreamItemKind, data string) error {
		item := &gollmv1.StreamItem{Kind: kind, Data: []byte(data)}
		if kind == gollmv1.StreamItemKind_STREAM_ITEM_KIND_ERROR {
			item.Failure = &gollmv1.Failure{Reason: "ENFORCEMENT_UNAVAILABLE"}
		}
		return stream.Send(item)
	})
}

func (p *gatewayStreamPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.RequestURI() != tgStreamBFFPath || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("X-Api-Key") != "" || r.Header.Get("X-Local-Secret") != "" {
		p.t.Errorf("unexpected BFF request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	body, _ := io.ReadAll(r.Body)
	key := p.check("demo-group", string(body), r.Header.Values("Idempotency-Key"), r.Header.Values("Authorization"))
	w.Header().Set("Cache-Control", "private, no-store")
	if key == "deny-key" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":403,"reason":"BUDGET_EXHAUSTED","error":"the model gateway denied the request"}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Set-Cookie", "must-not-reach-local-client")
	_ = p.serve(r.Context(), key, func(_ gollmv1.StreamItemKind, data string) error {
		if _, err := io.WriteString(w, tgFrame(data)); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
}

func tgStreamGateway(t *testing.T, mode string) (*Server, *gatewayStreamPeer, *fake) {
	t.Helper()
	fresh(t)
	local := &fake{t: t, ctype: "application/json", reply: `{"id":"local"}`}
	setup(t, provider.Chat, local)
	p := &gatewayStreamPeer{t: t, canceled: make(chan struct{}, 1)}
	if mode == "managed" {
		iam, _ := startIAM(t, "stream-proof")
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		g := grpc.NewServer()
		gollmv1.RegisterModelProxyServiceServer(g, p)
		go g.Serve(lis)
		t.Cleanup(g.Stop)
		writeTGConfig(t, iam, "http://"+lis.Addr().String())
	} else {
		iam, _ := startExternalIAM(t, []externalProofReply{{bearer: "stream-proof", ttl: 120}})
		bff := httptest.NewServer(p)
		t.Cleanup(bff.Close)
		writeExternalTGConfig(t, iam, bff.URL, externalConfigScopes)
	}
	return tgServer(t), p, local
}

func TestTokenGatewayRoutedStream(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			s, peer, local := tgStreamGateway(t, mode)
			for _, row := range []struct {
				key, tail string
				status    int
				localCode int
				in, out   int
			}{
				{"settlement-key", tgFrame(tgStreamError), 200, 503, 11, 7},
				{"success-key", "", 200, 200, 11, 7},
				{"deny-key", "", 403, 403, 0, 0},
			} {
				t.Run(row.key, func(t *testing.T) {
					w := tgDo(t, s, http.MethodPost, tgStreamPath, tgStreamBody, map[string]string{"Idempotency-Key": row.key, "X-Local-Secret": "not-for-upstream"})
					if w.Code != row.status {
						t.Fatalf("gateway status = %d, want %d: %s", w.Code, row.status, w.Body)
					}
					if row.status == 200 {
						if !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream" || w.Header().Get("Set-Cookie") != "" ||
							w.Body.String() != tgFrame(tgStreamDelta)+tgFrame(tgStreamTerminal)+row.tail {
							t.Fatalf("SSE response flushed=%v headers=%v body=%q", w.Flushed, w.Header(), w.Body)
						}
					} else if w.Flushed || !strings.Contains(w.Body.String(), "BUDGET_EXHAUSTED") {
						t.Fatalf("pre-commit budget refusal flushed=%v body=%q", w.Flushed, w.Body)
					}
					records := usage.Load(time.Time{})
					if len(records) == 0 {
						t.Fatal("no local usage row for routed stream")
					}
					r := records[len(records)-1]
					if r.Provider != "token-gateway" || r.Model != "token-gateway/demo-group" || r.Status != row.localCode || r.Input != row.in || r.Output != row.out {
						t.Fatalf("local stream usage = %+v, want status=%d input=%d output=%d", r, row.localCode, row.in, row.out)
					}
				})
			}
			if peer.calls.Load() != 3 || local.calls != 0 || len(usage.Load(time.Time{})) != 3 {
				t.Fatalf("upstream=%d vendor=%d usage=%d; want 3, 0, 3", peer.calls.Load(), local.calls, len(usage.Load(time.Time{})))
			}
		})
	}
}

func TestTokenGatewayRoutedStreamDisconnect(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			s, peer, local := tgStreamGateway(t, mode)
			done := make(chan struct{})
			front := s.Front()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				front.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+tgStreamPath, strings.NewReader(tgStreamBody))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Idempotency-Key", "cancel-key")
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("gateway answered %d before the first SSE frame", res.StatusCode)
			}
			r := bufio.NewReader(res.Body)
			line, err := r.ReadString('\n')
			if err != nil || line != "data: "+tgStreamDelta+"\r\n" {
				t.Fatalf("first flushed line = %q, %v", line, err)
			}
			if err := res.Body.Close(); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			select {
			case <-peer.canceled:
			case <-ctx.Done():
				t.Fatal("closing the response did not cancel the upstream request")
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("Magpie did not finish the canceled call")
			}
			records := usage.Load(time.Time{})
			if peer.calls.Load() != 1 || local.calls != 0 || len(records) != 1 || !records[0].Canceled() {
				t.Fatalf("upstream=%d local=%d usage=%+v; want one upstream attempt, no fallback, one canceled usage row", peer.calls.Load(), local.calls, records)
			}
		})
	}
}

func TestTokenGatewayStreamIngressRefusesBeforeDispatch(t *testing.T) {
	s, peer, local := tgStreamGateway(t, "external")
	keys, secrets := newCaller(t, "Held")
	if _, err := access.Update("models-key", access.Change{Key: keys[0].ID, Models: []string{"token-gateway/other-model"}}); err != nil {
		t.Fatal(err)
	}
	w := tgDo(t, s, http.MethodPost, tgStreamPath, tgStreamBody, map[string]string{"Authorization": "Bearer " + secrets[0]})
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "gateway key") {
		t.Errorf("local key check returned %d: %s", w.Code, w.Body)
	}
	for _, keys := range [][]string{{"a", "b"}, {"a,b"}, {""}, {" a"}} {
		r := httptest.NewRequest(http.MethodPost, tgStreamPath, strings.NewReader(tgStreamBody))
		r.Header["Idempotency-Key"] = keys
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Idempotency-Key") {
			t.Errorf("keys %q returned %d: %s", keys, w.Code, w.Body)
		}
	}
	if peer.calls.Load() != 0 || local.calls != 0 {
		t.Fatalf("local refusal dispatched: upstream=%d local=%d", peer.calls.Load(), local.calls)
	}
}

func TestTokenGatewayStreamRouteSubset(t *testing.T) {
	s, peer, local := tgStreamGateway(t, "external")
	server := httptest.NewServer(s.Front())
	t.Cleanup(server.Close)
	for _, path := range []string{"/v1/responses", CodexPath + "/responses"} {
		t.Run(path, func(t *testing.T) {
			client, res, err := dialSock(t, server, path, nil)
			if err != nil {
				t.Fatalf("open socket: %v (%v)", err, res)
			}
			frames := client.turn(`{"type":"response.create","model":"token-gateway/demo-group","input":"hello"}`)
			got := last(frames)
			if got.Get("type").String() != "error" || !strings.Contains(got.Raw, "does not serve streaming on this route") {
				t.Fatalf("socket turn = %v, want route refusal", frames)
			}
		})
	}
	w := tgDo(t, s, http.MethodPost, "/api/chat", `{"model":"token-gateway/demo-group","messages":[{"role":"user","content":"hi"}]}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "does not serve streaming on this route") {
		t.Errorf("Ollama stream returned %d: %s", w.Code, w.Body)
	}
	if peer.calls.Load() != 0 || local.calls != 0 {
		t.Fatalf("unsupported route dispatched: upstream=%d local=%d", peer.calls.Load(), local.calls)
	}
}

func TestTokenGatewayMessagesStreamNamesEvents(t *testing.T) {
	fresh(t)
	iamURL, _ := startExternalIAM(t, nil)
	const start = `{"type":"message_start", "message":{"id":"msg_test","usage":{"input_tokens":11}}}`
	const delta = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`
	const end = `{"type":"message_stop"}`
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/token-gateway/messages/demo-group:stream" || !slices.Equal(r.Header.Values("Authorization"), []string{"Bearer external-proof"}) {
			t.Errorf("wrong Messages route or bearer: %s", r.URL)
		}
		key := r.Header.Get("Idempotency-Key")
		if len(r.Header.Values("Idempotency-Key")) != 1 || len(key) != 32 {
			t.Errorf("Magpie did not mint one key: %q", key)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, tgFrame(start)+tgFrame(delta)+tgFrame(end))
	}))
	t.Cleanup(bff.Close)
	writeExternalTGConfig(t, iamURL, bff.URL, externalConfigScopes)
	s := tgServer(t)
	w := tgDo(t, s, http.MethodPost, "/v1/messages", `{"model":"token-gateway/demo-group","stream":true,"messages":[],"max_tokens":10}`, nil)
	want := "event: message_start\r\n" + tgFrame(start) + "event: message_delta\r\n" + tgFrame(delta) + "event: message_stop\r\n" + tgFrame(end)
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("Messages stream = %d %q, want 200 %q", w.Code, w.Body, want)
	}
	r := lastUsage(t)
	if r.Input != 11 || r.Output != 7 {
		t.Fatalf("Messages stream usage = %+v", r)
	}
}
