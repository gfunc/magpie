package tokengateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const portModelID = "demo-group"
const portUnaryBody = `{"model":"demo-group","messages":[]}`
const portUnaryReply = `{"id":"first-result", "choices":[]}`

type streamPortCase struct {
	protocol Protocol
	path     string
	body     string
	delta    string
	terminal string
	failure  string
	fault    string
}

var streamPortCases = []streamPortCase{
	{Chat, "/chat/completions", `{"model":"demo-group","messages":[],"stream":true}`,
		` {"id":"one", "choices":[]} `, `[DONE]`,
		`{"error":{"type":"ENFORCEMENT_UNAVAILABLE","code":"ENFORCEMENT_UNAVAILABLE","message":"settlement unavailable","status":200}}`,
		`{"error":{"type":"UPSTREAM_ERROR","code":"UPSTREAM_ERROR","message":"the model stream was interrupted","status":502}}`},
	{Responses, "/responses", `{"model":"demo-group","input":"hello","stream":true}`,
		`{"type":"response.output_text.delta", "delta":"hello"}`, `{"type":"response.completed", "response":{"id":"resp_demo"}}`,
		`{"error":{"type":"ENFORCEMENT_UNAVAILABLE","code":"ENFORCEMENT_UNAVAILABLE","message":"settlement unavailable","status":200}}`,
		`{"error":{"type":"UPSTREAM_ERROR","code":"UPSTREAM_ERROR","message":"the model stream was interrupted","status":502}}`},
	{Messages, "/messages", `{"model":"demo-group","messages":[],"max_tokens":10,"stream":true}`,
		`{"type":"message_start", "message":{"id":"msg_demo"}}`, `{"type":"message_stop"}`,
		`{"type":"error","error":{"type":"ENFORCEMENT_UNAVAILABLE","message":"settlement unavailable","status":200}}`,
		`{"type":"error","error":{"type":"UPSTREAM_ERROR","message":"the model stream was interrupted","status":502}}`},
}

type portRefusal struct {
	key, reason string
	grpc        codes.Code
	http        int
}

var portRefusals = []portRefusal{
	{"unauthenticated", "UNAUTHENTICATED", codes.Unauthenticated, 401},
	{"deny", "PERMISSION_DENIED", codes.PermissionDenied, 403},
	{"budget", "BUDGET_EXHAUSTED", codes.PermissionDenied, 403},
	{"rate", "RATE_LIMITED", codes.ResourceExhausted, 429},
	{"iam-fault", "ENFORCEMENT_UNAVAILABLE", codes.Unavailable, 503},
	{"no-price", "NO_PRICED_DEPLOYMENT", codes.Unavailable, 503},
	{"upstream-refused", "UPSTREAM_ERROR", codes.FailedPrecondition, 400},
}

type portPeer struct {
	gollmv1.UnimplementedModelProxyServiceServer
	*reportPeer
	t        *testing.T
	mu       sync.Mutex
	attempts map[string]int
	executed int
	canceled chan string
	waiting  chan struct{}
}

func (p *portPeer) checkRequest(modelID string, body []byte, key string, tc streamPortCase) {
	if modelID != portModelID || string(body) != tc.body {
		p.t.Errorf("%s got model=%q body=%q, want %q and %q", key, modelID, body, portModelID, tc.body)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts[key]++
}

func (p *portPeer) checkGRPC(ctx context.Context, write bool) string {
	md, _ := metadata.FromIncomingContext(ctx)
	key := md.Get("idempotency-key")
	if !slices.Equal(md.Get("authorization"), []string{"Bearer parity-proof"}) ||
		(write && (len(key) != 1 || key[0] == "")) || (!write && len(key) != 0) || len(md.Get("x-api-key")) != 0 {
		p.t.Errorf("gRPC credentials or key metadata do not match the port call: %v", md)
	}
	return requestKey(ctx)
}

func (p *portPeer) ListPublicModels(ctx context.Context, _ *gollmv1.ListPublicModelsRequest) (*gollmv1.ListPublicModelsResponse, error) {
	p.checkGRPC(ctx, false)
	return &gollmv1.ListPublicModelsResponse{Models: []*gollmv1.PublicModel{{ModelId: portModelID, DisplayName: "Demo", Status: gollmv1.ModelStatus_MODEL_STATUS_ENABLED}}}, nil
}

func (p *portPeer) unary(key, modelID string, body []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if key != "unary-key" || modelID != portModelID {
		p.t.Errorf("unexpected unary address model=%q key=%q", modelID, key)
	}
	if string(body) != portUnaryBody {
		return false
	}
	if p.attempts[key] == 0 {
		p.executed++
	}
	p.attempts[key]++
	return true
}

func (p *portPeer) ChatCompletions(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	if !p.unary(p.checkGRPC(ctx, true), req.GetModelId(), req.GetBody()) {
		return nil, portStatus(codes.Unavailable, "ENFORCEMENT_UNAVAILABLE")
	}
	return &gollmv1.UnaryResponse{Status: 200, Body: []byte(portUnaryReply), InvocationId: "inv_private"}, nil
}

func portStatus(code codes.Code, reason string) error {
	s, err := status.New(code, "private-upstream-diagnostic").WithDetails(&errdetails.ErrorInfo{Domain: "gollm", Reason: reason})
	if err != nil {
		panic(err)
	}
	return s.Err()
}

func (p *portPeer) frames(ctx context.Context, key string, tc streamPortCase, send func(kind gollmv1.StreamItemKind, data, failure string) error) error {
	for _, refused := range portRefusals {
		if key == refused.key {
			return portStatus(refused.grpc, refused.reason)
		}
	}
	switch key {
	case "empty":
		return nil
	case "cancel-before-first":
		close(p.waiting)
		<-ctx.Done()
		p.canceled <- key
		return ctx.Err()
	}
	if err := send(gollmv1.StreamItemKind_STREAM_ITEM_KIND_DELTA, tc.delta, ""); err != nil {
		return err
	}
	switch key {
	case "cancel", "sink-stopped":
		<-ctx.Done()
		p.canceled <- key
		return ctx.Err()
	case "cut":
		return nil
	}
	if err := send(gollmv1.StreamItemKind_STREAM_ITEM_KIND_TERMINAL, tc.terminal, ""); err != nil {
		return err
	}
	if key == "settlement-fault" {
		return send(gollmv1.StreamItemKind_STREAM_ITEM_KIND_ERROR, tc.failure, "ENFORCEMENT_UNAVAILABLE")
	}
	return nil
}

func (p *portPeer) stream(req *gollmv1.UnaryRequest, stream grpc.ServerStreamingServer[gollmv1.StreamItem], tc streamPortCase) error {
	ctx := stream.Context()
	key := p.checkGRPC(ctx, true)
	p.checkRequest(req.GetModelId(), req.GetBody(), key, tc)
	return p.frames(ctx, key, tc, func(kind gollmv1.StreamItemKind, data, failure string) error {
		item := &gollmv1.StreamItem{Kind: kind, Data: []byte(data)}
		if failure != "" {
			item.Failure = &gollmv1.Failure{Reason: failure}
		}
		return stream.Send(item)
	})
}

func (p *portPeer) StreamChatCompletions(req *gollmv1.UnaryRequest, stream grpc.ServerStreamingServer[gollmv1.StreamItem]) error {
	return p.stream(req, stream, streamPortCases[0])
}

func (p *portPeer) StreamResponses(req *gollmv1.UnaryRequest, stream grpc.ServerStreamingServer[gollmv1.StreamItem]) error {
	return p.stream(req, stream, streamPortCases[1])
}

func (p *portPeer) StreamMessages(req *gollmv1.UnaryRequest, stream grpc.ServerStreamingServer[gollmv1.StreamItem]) error {
	return p.stream(req, stream, streamPortCases[2])
}

func (p *portPeer) bff() http.Handler {
	report := reportHTTP(p.reportPeer)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.EscapedPath(), "/v1/token-gateway")
		key := r.Header.Get("Idempotency-Key")
		keys := r.Header.Values("Idempotency-Key")
		if !slices.Equal(r.Header.Values("Authorization"), []string{"Bearer parity-proof"}) || r.Header.Get("X-Api-Key") != "" || r.URL.RawQuery != "" ||
			r.Method == http.MethodPost && (len(keys) != 1 || key == "" || r.Header.Get("Content-Type") != "application/json") ||
			r.Method == http.MethodGet && len(keys) != 0 {
			p.t.Errorf("invalid BFF request: %s %s %+v", r.Method, r.URL, r.Header)
		}
		w.Header().Set("Cache-Control", "private, no-store")
		switch {
		case r.Method == http.MethodGet && path == "/models":
			fmt.Fprint(w, `{"models":[{"model_id":"demo-group","display_name":"Demo","status":"MODEL_STATUS_ENABLED"}]}`)
		case r.Method == http.MethodPost && path == "/chat/completions/demo-group":
			body, _ := io.ReadAll(r.Body)
			if p.unary(key, portModelID, body) {
				fmt.Fprint(w, portUnaryReply)
			} else {
				portHTTPRefusal(w, 503, "ENFORCEMENT_UNAVAILABLE")
			}
		case strings.HasPrefix(path, "/invocations"):
			report.ServeHTTP(w, r)
		default:
			for _, tc := range streamPortCases {
				if r.Method == http.MethodPost && path == tc.path+"/demo-group:stream" {
					p.bffStream(w, r, key, tc)
					return
				}
			}
			p.t.Errorf("unexpected BFF route %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func portHTTPRefusal(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"code":%d,"reason":%q,"error":"request refused"}`, code, reason)
}

func (p *portPeer) bffStream(w http.ResponseWriter, r *http.Request, key string, tc streamPortCase) {
	body, _ := io.ReadAll(r.Body)
	p.checkRequest(portModelID, body, key, tc)
	for _, refused := range portRefusals {
		if key == refused.key {
			portHTTPRefusal(w, refused.http, refused.reason)
			return
		}
	}
	if key == "empty" {
		portHTTPRefusal(w, 502, "UPSTREAM_ERROR")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, ": comment\r\n")
	_ = p.frames(r.Context(), key, tc, func(_ gollmv1.StreamItemKind, data, _ string) error {
		if _, err := fmt.Fprintf(w, "data: %s\r\n\r\n", data); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
	if key == "cut" {
		fmt.Fprintf(w, "data: %s\r\n\r\n", tc.fault)
	}
}

func dialPortPeer(t *testing.T, mode string, p *portPeer) ModelClient {
	t.Helper()
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		want := "urn:ietf:params:oauth:grant-type:token-exchange"
		if mode == "external" {
			want = "urn:uco:oauth:grant-type:external-application"
		}
		if r.URL.Path != "/oauth/token" || r.PostForm.Get("grant_type") != want || r.PostForm.Get("audience") != "app:2" ||
			(r.PostForm.Get("scope") != "") != (mode == "external") {
			t.Errorf("wrong IAM request for %s", mode)
		}
		fmt.Fprint(w, `{"access_token":"parity-proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(iam.Close)
	secret := secretFile(t, 0o600)
	var c ModelClient
	var closeFn func() error
	var err error
	if mode == "managed" {
		lis, listenErr := net.Listen("tcp", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatal(listenErr)
		}
		srv := grpc.NewServer()
		gollmv1.RegisterModelProxyServiceServer(srv, p)
		gollmv1.RegisterReporterServiceServer(srv, p.reportPeer)
		go srv.Serve(lis)
		t.Cleanup(srv.Stop)
		cfg := testConfig(iam.URL+"/oauth/token", secret)
		cfg.GollmGRPCAddr = "http://" + lis.Addr().String()
		c, closeFn, err = DialManaged(context.Background(), cfg)
	} else {
		bff := httptest.NewServer(p.bff())
		t.Cleanup(bff.Close)
		c, closeFn, err = DialExternal(context.Background(), directExternalConfig(iam.URL+"/oauth/token", bff.URL, secret))
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeFn() })
	return c
}

func TestTokenGatewayTypedPortParity(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			peer := &portPeer{t: t, reportPeer: &reportPeer{lateState: "pending"}, attempts: map[string]int{}, canceled: make(chan string, 3), waiting: make(chan struct{})}
			client := dialPortPeer(t, mode, peer)
			reporter := reporterFor(t, client)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "caller-token", "idempotency-key", "caller-key", "x-api-key", "provider-key"))
			t.Run("list", func(t *testing.T) {
				got, err := client.List(ctx)
				want := []PublicModel{{ModelID: portModelID, DisplayName: "Demo", Status: "MODEL_STATUS_ENABLED"}}
				if err != nil || !slices.Equal(got.Models, want) {
					t.Fatalf("list = %+v, %v; want %+v", got, err, want)
				}
			})
			t.Run("unary-retry", func(t *testing.T) {
				call := ModelCall{Protocol: Chat, ModelID: portModelID, Key: "unary-key", Body: []byte(portUnaryBody)}
				for range 2 {
					got, err := client.Unary(ctx, call)
					if err != nil || got.Status != 200 || string(got.Body) != portUnaryReply {
						t.Fatalf("unary = %+v, %v", got, err)
					}
				}
				call.Body = []byte(`{"model":"demo-group","messages":[{"role":"user","content":"different"}]}`)
				got, err := client.Unary(ctx, call)
				if err != nil {
					var r *Refusal
					if !errors.As(err, &r) || r.Status != 503 || r.Reason != "ENFORCEMENT_UNAVAILABLE" {
						t.Fatalf("changed request = %+v, want 503 with the model refusal", err)
					}
				} else if got.Status != 503 || !strings.Contains(string(got.Body), `"reason":"ENFORCEMENT_UNAVAILABLE"`) {
					t.Fatalf("changed request = %+v, want 503 with the model refusal", got)
				}
				peer.mu.Lock()
				defer peer.mu.Unlock()
				if peer.attempts[call.Key] != 2 || peer.executed != 1 {
					t.Fatalf("exact retries/executions = %d/%d, want 2/1", peer.attempts[call.Key], peer.executed)
				}
			})
			for _, tc := range streamPortCases {
				t.Run(string(tc.protocol), func(t *testing.T) {
					delta := Frame{Kind: FrameDelta, Data: []byte(tc.delta)}
					terminal := Frame{Kind: FrameTerminal, Data: []byte(tc.terminal)}
					for _, row := range []struct {
						key  string
						want []Frame
					}{
						{"success", []Frame{delta, terminal}},
						{"settlement-fault", []Frame{delta, terminal, {Kind: FrameError, Data: []byte(tc.failure), Failure: "ENFORCEMENT_UNAVAILABLE"}}},
						{"cut", []Frame{delta, {Kind: FrameError, Data: []byte(tc.fault), Failure: "UPSTREAM_ERROR"}}},
					} {
						t.Run(row.key, func(t *testing.T) {
							var got []Frame
							call := ModelCall{Protocol: tc.protocol, ModelID: portModelID, Body: []byte(tc.body), Key: row.key}
							err := client.Stream(ctx, call, func(f Frame) error { got = append(got, f); return nil })
							if err != nil || !reflect.DeepEqual(got, row.want) {
								t.Fatalf("Stream frames=%+v err=%v; want %+v and nil", got, err, row.want)
							}
						})
					}
				})
			}
			t.Run("refusals", func(t *testing.T) {
				rows := append(slices.Clone(portRefusals), portRefusal{key: "empty", http: 502, reason: "UPSTREAM_ERROR"})
				for _, refused := range rows {
					t.Run(refused.key, func(t *testing.T) {
						call := ModelCall{Protocol: Chat, ModelID: portModelID, Body: []byte(streamPortCases[0].body), Key: refused.key}
						err := client.Stream(ctx, call, func(f Frame) error {
							t.Errorf("pre-first-frame refusal emitted %+v", f)
							return nil
						})
						assertPortRefusal(t, err, refused.http, refused.reason)
					})
				}
			})
			for _, key := range []string{"cancel", "sink-stopped"} {
				t.Run(key, func(t *testing.T) {
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					want := errors.New("sink closed")
					if key == "cancel" {
						want = context.Canceled
					}
					count := 0
					err := client.Stream(ctx, ModelCall{Protocol: Chat, ModelID: portModelID, Body: []byte(streamPortCases[0].body), Key: key}, func(f Frame) error {
						count++
						if f.Kind != FrameDelta {
							t.Errorf("canceled stream got %v", f.Kind)
						}
						if key == "cancel" {
							cancel()
							return nil
						}
						return want
					})
					if !errors.Is(err, want) || count != 1 {
						t.Fatalf("Stream delivered %d frames and returned %v, want one delta and %v", count, err, want)
					}
					select {
					case got := <-peer.canceled:
						if got != key {
							t.Fatalf("peer canceled %q, want %q", got, key)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("peer did not observe cancellation")
					}
					peer.mu.Lock()
					defer peer.mu.Unlock()
					if peer.attempts[key] != 1 {
						t.Fatalf("peer got %d attempts, want one and no reconnect", peer.attempts[key])
					}
				})
			}
			t.Run("cancel-before-first", func(t *testing.T) {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				key := "cancel-before-first"
				result := make(chan error, 1)
				go func() {
					result <- client.Stream(ctx, ModelCall{Protocol: Chat, ModelID: portModelID, Body: []byte(streamPortCases[0].body), Key: key}, func(f Frame) error {
						return fmt.Errorf("unexpected frame before upstream replied: %+v", f)
					})
				}()
				select {
				case <-peer.waiting:
					cancel()
				case err := <-result:
					t.Fatalf("Stream returned before upstream replied: %v", err)
				case <-ctx.Done():
					t.Fatal("upstream did not receive the stream call")
				}
				select {
				case err := <-result:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("Stream = %v, want context.Canceled", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("Stream did not return after cancellation")
				}
				select {
				case got := <-peer.canceled:
					if got != key {
						t.Fatalf("upstream canceled %q, want %q", got, key)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("upstream did not observe cancellation")
				}
			})
			t.Run("free-usage", func(t *testing.T) {
				id, err := reporter.Open(ctx, &gollmv1.CreateInvocationRequest{Id: "inv_free"}, "open-free")
				if id != "inv_free" || err != nil {
					t.Fatalf("free open = %q, %v", id, err)
				}
				draft := testUsage("")
				draft.Kind = gollmv1.UsageKind_USAGE_KIND_INTERNAL
				draft.Provenance = gollmv1.UsageProvenance_USAGE_PROVENANCE_INTERNAL
				draft.Quantities = []*gollmv1.Quantity{{Kind: "request", Unit: "request", Value: "1"}}
				got, err := reporter.ReportUsage(ctx, id, draft, "free-usage")
				quantities := got.GetEvent().GetQuantities()
				if err != nil || got.GetEvent().GetId() != "ue_1" || got.GetEvent().GetKind() != draft.Kind || got.GetEvent().GetProvenance() != draft.Provenance ||
					len(quantities) != 1 || !proto.Equal(quantities[0], draft.Quantities[0]) {
					t.Fatalf("free usage ack = %v, %v", got, err)
				}
				peer.reportPeer.mu.Lock()
				defer peer.reportPeer.mu.Unlock()
				calls := peer.reportPeer.calls
				if len(calls) != 2 || calls[0].method != "open" || calls[1].method != "usage" {
					t.Fatalf("free operation must only open and append usage, got %+v", calls)
				}
			})
			t.Run("report-retry", func(t *testing.T) {
				id, err := reporter.Open(ctx, testOpen("inv_report"), "open-paid")
				if id != "inv_report" || err != nil {
					t.Fatalf("paid open = %q, %v", id, err)
				}
				for retry := range 2 {
					got, err := reporter.ReportUsage(ctx, id, testUsage("receipt-1"), "paid-usage")
					if err != nil || got.GetEvent().GetId() != "ue_1" || got.GetDuplicate() != (retry == 1) {
						t.Fatalf("paid usage ack = %v, %v", got, err)
					}
					late, err := reporter.ReportLate(ctx, &gollmv1.ReportLateEventRequest{InvocationId: id, Event: testCost("ue_1", "1.500")}, "paid-late")
					if err != nil || late.GetEvent().GetId() != "ce_late_1" || late.GetDuplicate() != (retry == 1) || late.GetCounterState() != "pending" ||
						late.GetEvent().GetProviderCost().GetOriginalAmount() != "1.500" || late.GetEvent().GetTenantCharge().GetOriginalAmount() != "2.000" {
						t.Fatalf("late ack = %v, %v", late, err)
					}
				}
			})
		})
	}
}

func assertPortRefusal(t *testing.T, err error, code int, reason string) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Status != code || r.Reason != reason || strings.Contains(r.Message, "private-upstream-diagnostic") {
		t.Fatalf("refusal = %+v, err=%v; want %d %s", r, err, code, reason)
	}
}
