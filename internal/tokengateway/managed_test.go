package tokengateway

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type managedFake struct {
	gollmv1.UnimplementedModelProxyServiceServer
	mu     sync.Mutex
	md     metadata.MD
	model  string
	body   []byte
	list   []*gollmv1.PublicModel
	reply  *gollmv1.UnaryResponse
	refuse *status.Status
}

func (f *managedFake) ChatCompletions(ctx context.Context, req *gollmv1.UnaryRequest) (*gollmv1.UnaryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.md, _ = metadata.FromIncomingContext(ctx)
	f.model, f.body = req.GetModelId(), req.GetBody()
	if f.refuse != nil {
		return nil, f.refuse.Err()
	}
	if f.reply != nil {
		return f.reply, nil
	}
	return &gollmv1.UnaryResponse{Status: 200, Body: []byte(`{"id":"gw"}`), InvocationId: "inv_1"}, nil
}

func (f *managedFake) ListPublicModels(ctx context.Context, _ *gollmv1.ListPublicModelsRequest) (*gollmv1.ListPublicModelsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.md, _ = metadata.FromIncomingContext(ctx)
	return &gollmv1.ListPublicModelsResponse{Models: f.list, NextPageToken: "next"}, nil
}

func dialFake(t *testing.T, f *managedFake, proof string) ModelClient {
	t.Helper()
	var calls atomic.Int64
	iam := iamServer(t, proof, 120, &calls)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	gollmv1.RegisterModelProxyServiceServer(srv, f)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	cfg := testConfig(iam.URL+"/oauth/token", secretFile(t, 0o600))
	cfg.GollmGRPCAddr = "http://" + lis.Addr().String()
	c, closeFn, err := DialManaged(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	return c
}

func TestManagedUnaryWire(t *testing.T) {
	f := &managedFake{}
	c := dialFake(t, f, "proof-abc")
	body := []byte(`{"model":"token-gateway/demo-group","messages":[]}`)
	reply, err := c.Unary(context.Background(), ModelCall{Protocol: Chat, ModelID: "demo-group", Body: body, Key: "key-1"})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Status != 200 || string(reply.Body) != `{"id":"gw"}` || reply.InvocationID != "inv_1" {
		t.Fatalf("reply = %+v", reply)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.model != "demo-group" || string(f.body) != string(body) {
		t.Fatalf("model=%q body=%s", f.model, f.body)
	}
	if got := f.md.Get("authorization"); len(got) != 1 || got[0] != "Bearer proof-abc" {
		t.Fatalf("authorization = %v", got)
	}
	if got := f.md.Get("idempotency-key"); len(got) != 1 || got[0] != "key-1" {
		t.Fatalf("idempotency-key = %v", got)
	}
}

func TestManagedRefusalMapping(t *testing.T) {
	st, _ := status.New(codes.PermissionDenied, `{"error":{"message":"denied"}}`).WithDetails(&errdetails.ErrorInfo{Reason: "BUDGET_EXHAUSTED", Domain: "gollm"})
	f := &managedFake{refuse: st}
	c := dialFake(t, f, "proof-abc")
	_, err := c.Unary(context.Background(), ModelCall{Protocol: Chat, ModelID: "demo-group", Body: []byte(`{}`), Key: "key-1"})
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a Refusal", err)
	}
	if refusal.Status != 403 || refusal.Reason != "BUDGET_EXHAUSTED" {
		t.Fatalf("refusal = %+v", refusal)
	}
}

func TestManagedUnsupportedProtocol(t *testing.T) {
	c := dialFake(t, &managedFake{}, "proof-abc")
	_, err := c.Unary(context.Background(), ModelCall{Protocol: Protocol("gemini"), ModelID: "x", Body: []byte(`{}`), Key: "k"})
	if !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("err = %v, want ErrUnsupportedProtocol", err)
	}
}

func TestTokenGatewayManagedRetrievalStreamUnsupported(t *testing.T) {
	c := dialFake(t, &managedFake{}, "proof-abc")
	err := c.Stream(context.Background(), ModelCall{Protocol: Rerank, ModelID: "x", Key: "k"}, func(Frame) error { return nil })
	if !errors.Is(err, ErrStreamUnsupported) {
		t.Fatalf("err = %v, want ErrStreamUnsupported", err)
	}
}

func TestManagedList(t *testing.T) {
	f := &managedFake{list: []*gollmv1.PublicModel{{ModelId: "demo-group", DisplayName: "Demo"}}}
	c := dialFake(t, f, "proof-abc")
	page, err := c.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Models) != 1 || page.Models[0].ModelID != "demo-group" || page.NextPageToken != "next" {
		t.Fatalf("page = %+v", page)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.md.Get("authorization"); len(got) != 1 || got[0] != "Bearer proof-abc" {
		t.Fatalf("authorization = %v", got)
	}
	if got := f.md.Get("idempotency-key"); len(got) != 0 {
		t.Fatalf("a read carried an idempotency-key: %v", got)
	}
}
