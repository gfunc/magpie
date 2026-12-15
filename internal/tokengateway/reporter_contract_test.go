package tokengateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type reporterContract interface {
	Open(context.Context, *gollmv1.CreateInvocationRequest, string) (string, error)
	ReportUsage(context.Context, string, *gollmv1.UsageEventDraft, string) (*gollmv1.ReportUsageEventResponse, error)
	ReportCost(context.Context, string, *gollmv1.CostEventDraft, string) (*gollmv1.ReportCostEventResponse, error)
	ReportLate(context.Context, *gollmv1.ReportLateEventRequest, string) (*gollmv1.ReportLateEventResponse, error)
	Batch(context.Context, *gollmv1.BatchReportEventsRequest, string) (*gollmv1.BatchReportEventsResponse, error)
	Correct(context.Context, *gollmv1.CorrectCostEventRequest, string) (*gollmv1.CorrectCostEventResponse, error)
	Reconcile(context.Context, *gollmv1.ReconcileInvocationRequest, string) (*gollmv1.ReconcileInvocationResponse, error)
	Get(context.Context, string) (*gollmv1.GetInvocationResponse, error)
}

type reportCall struct {
	method        string
	authorization []string
	key           []string
	request       proto.Message
}

type reportResult struct {
	request  []byte
	response []byte
}

type reportPeer struct {
	gollmv1.UnimplementedReporterServiceServer
	mu        sync.Mutex
	calls     []reportCall
	results   map[string]reportResult
	denyOpen  bool
	lateState string
}

func (p *reportPeer) record(ctx context.Context, method string, request proto.Message) {
	md, _ := metadata.FromIncomingContext(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, reportCall{method: method, authorization: append([]string(nil), md.Get("authorization")...), key: append([]string(nil), md.Get("idempotency-key")...), request: proto.Clone(request)})
}

func (p *reportPeer) replay(method, key string, request, response proto.Message) (bool, error) {
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	previous, ok := p.results[method+"\x00"+key]
	if !ok {
		return false, nil
	}
	if string(previous.request) != string(body) {
		return false, status.Error(codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
	}
	if err := proto.Unmarshal(previous.response, response); err != nil {
		return false, err
	}
	return true, nil
}

func (p *reportPeer) commit(method, key string, request, response proto.Message) {
	req, _ := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	resp, _ := proto.MarshalOptions{Deterministic: true}.Marshal(response)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.results == nil {
		p.results = map[string]reportResult{}
	}
	p.results[method+"\x00"+key] = reportResult{request: req, response: resp}
}

func requestKey(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get("idempotency-key")
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (p *reportPeer) CreateInvocation(ctx context.Context, req *gollmv1.CreateInvocationRequest) (*gollmv1.Invocation, error) {
	p.record(ctx, "open", req)
	if p.denyOpen {
		return nil, status.Error(codes.PermissionDenied, "PERMISSION_DENIED")
	}
	key := requestKey(ctx)
	resp := &gollmv1.Invocation{}
	duplicate, err := p.replay("open", key, req, resp)
	if err != nil || duplicate {
		return resp, err
	}
	resp = &gollmv1.Invocation{Id: req.GetId(), Attribution: req.GetAttribution(), ProviderRateCardId: req.GetProviderRateCardId(), TenantRateCardId: req.GetTenantRateCardId()}
	p.commit("open", key, req, resp)
	return resp, nil
}

func (p *reportPeer) ReportUsageEvent(ctx context.Context, req *gollmv1.ReportUsageEventRequest) (*gollmv1.ReportUsageEventResponse, error) {
	p.record(ctx, "usage", req)
	key := requestKey(ctx)
	resp := &gollmv1.ReportUsageEventResponse{}
	duplicate, err := p.replay("usage", key, req, resp)
	if err != nil {
		return resp, err
	}
	if duplicate {
		resp.Duplicate = true
		return resp, nil
	}
	resp = &gollmv1.ReportUsageEventResponse{Event: &gollmv1.UsageEvent{Id: "ue_1", InvocationId: req.GetInvocationId(), UpstreamReceiptId: req.GetEvent().GetUpstreamReceiptId(), Kind: req.GetEvent().GetKind(), Quantities: req.GetEvent().GetQuantities(), Outcome: req.GetEvent().GetOutcome(), Provenance: req.GetEvent().GetProvenance(), OccurredAt: req.GetEvent().GetOccurredAt()}}
	p.commit("usage", key, req, resp)
	return resp, nil
}

func (p *reportPeer) ReportCostEvent(ctx context.Context, req *gollmv1.ReportCostEventRequest) (*gollmv1.ReportCostEventResponse, error) {
	p.record(ctx, "cost", req)
	key := requestKey(ctx)
	resp := &gollmv1.ReportCostEventResponse{}
	duplicate, err := p.replay("cost", key, req, resp)
	if err != nil {
		return resp, err
	}
	if duplicate {
		resp.Duplicate = true
		return resp, nil
	}
	resp = &gollmv1.ReportCostEventResponse{Event: &gollmv1.CostEvent{Id: "ce_1", InvocationId: req.GetInvocationId(), UsageEventId: req.GetEvent().GetUsageEventId(), Kind: req.GetEvent().GetKind(), ProviderCost: req.GetEvent().GetProviderCost(), TenantCharge: req.GetEvent().GetTenantCharge(), ChannelMultiplier: req.GetEvent().GetChannelMultiplier(), Provenance: req.GetEvent().GetProvenance()}}
	p.commit("cost", key, req, resp)
	return resp, nil
}

func (p *reportPeer) ReportLateEvent(ctx context.Context, req *gollmv1.ReportLateEventRequest) (*gollmv1.ReportLateEventResponse, error) {
	p.record(ctx, "late", req)
	key := requestKey(ctx)
	resp := &gollmv1.ReportLateEventResponse{}
	duplicate, err := p.replay("late", key, req, resp)
	if err != nil {
		return resp, err
	}
	if duplicate {
		resp.Duplicate = true
		return resp, nil
	}
	state := p.lateState
	if state == "" {
		state = "ledger_only"
	}
	resp = &gollmv1.ReportLateEventResponse{Event: &gollmv1.CostEvent{Id: "ce_late_1", InvocationId: req.GetInvocationId(), UsageEventId: req.GetEvent().GetUsageEventId(), Kind: req.GetEvent().GetKind(), ProviderCost: req.GetEvent().GetProviderCost(), TenantCharge: req.GetEvent().GetTenantCharge(), ChannelMultiplier: req.GetEvent().GetChannelMultiplier(), Provenance: req.GetEvent().GetProvenance()}, CounterState: state}
	p.commit("late", key, req, resp)
	return resp, nil
}

func (p *reportPeer) BatchReportEvents(ctx context.Context, req *gollmv1.BatchReportEventsRequest) (*gollmv1.BatchReportEventsResponse, error) {
	p.record(ctx, "batch", req)
	key := requestKey(ctx)
	resp := &gollmv1.BatchReportEventsResponse{}
	duplicate, err := p.replay("batch", key, req, resp)
	if err != nil || duplicate {
		return resp, err
	}
	resp = &gollmv1.BatchReportEventsResponse{Duplicates: 1}
	for i, event := range req.GetUsage() {
		resp.Usage = append(resp.Usage, &gollmv1.UsageEvent{Id: fmt.Sprintf("ue_batch_%d", i+1), InvocationId: req.GetInvocationId(), UpstreamReceiptId: event.GetUpstreamReceiptId(), Quantities: event.GetQuantities()})
	}
	for i, event := range req.GetCosts() {
		resp.Costs = append(resp.Costs, &gollmv1.CostEvent{Id: fmt.Sprintf("ce_batch_%d", i+1), InvocationId: req.GetInvocationId(), UsageEventId: event.GetUsageEventId(), ProviderCost: event.GetProviderCost(), TenantCharge: event.GetTenantCharge()})
	}
	p.commit("batch", key, req, resp)
	return resp, nil
}

func (p *reportPeer) GetInvocation(_ context.Context, req *gollmv1.GetInvocationRequest) (*gollmv1.GetInvocationResponse, error) {
	p.record(context.Background(), "get", req)
	return &gollmv1.GetInvocationResponse{Invocation: &gollmv1.Invocation{Id: req.GetInvocationId()}, Usage: []*gollmv1.UsageEvent{{Id: "ue_1", InvocationId: req.GetInvocationId()}}, Costs: []*gollmv1.CostEvent{{Id: "ce_1", InvocationId: req.GetInvocationId(), UsageEventId: "ue_1", ProviderCost: testMoney("1.500"), TenantCharge: testMoney("2.000")}}}, nil
}

func (p *reportPeer) CorrectCostEvent(ctx context.Context, req *gollmv1.CorrectCostEventRequest) (*gollmv1.CorrectCostEventResponse, error) {
	p.record(ctx, "correct", req)
	key := requestKey(ctx)
	resp := &gollmv1.CorrectCostEventResponse{}
	duplicate, err := p.replay("correct", key, req, resp)
	if err != nil || duplicate {
		return resp, err
	}
	resp = &gollmv1.CorrectCostEventResponse{Reversal: &gollmv1.CostEvent{Id: "ce_reversal", InvocationId: req.GetInvocationId(), ReversesEventId: req.GetOriginalEventId()}, Replacement: &gollmv1.CostEvent{Id: "ce_replacement", InvocationId: req.GetInvocationId(), CorrectionId: "corr_1", ProviderCost: req.GetReplacement().GetProviderCost(), TenantCharge: req.GetReplacement().GetTenantCharge()}, Impact: &gollmv1.CorrectionImpact{CorrectionId: "corr_1", OriginalEventId: req.GetOriginalEventId(), ReversalEventId: "ce_reversal", ReplacementEventId: "ce_replacement", ReversalProvider: "-1.500", ReplacementProvider: req.GetReplacement().GetProviderCost().GetReportingAmount(), NetProviderDelta: "0.500", Currency: "CNY"}}
	p.commit("correct", key, req, resp)
	return resp, nil
}

func (p *reportPeer) ReconcileInvocation(ctx context.Context, req *gollmv1.ReconcileInvocationRequest) (*gollmv1.ReconcileInvocationResponse, error) {
	p.record(ctx, "reconcile", req)
	key := requestKey(ctx)
	resp := &gollmv1.ReconcileInvocationResponse{}
	duplicate, err := p.replay("reconcile", key, req, resp)
	if err != nil || duplicate {
		return resp, err
	}
	resp = &gollmv1.ReconcileInvocationResponse{Item: &gollmv1.ReconciliationItem{ItemId: req.GetItemId(), Status: "resolved", Kind: "reconciliation_pending", ProviderDelta: "0", Currency: "CNY"}}
	p.commit("reconcile", key, req, resp)
	return resp, nil
}

type costServicePeer interface {
	GetInvocation(context.Context, *gollmv1.GetInvocationRequest) (*gollmv1.GetInvocationResponse, error)
	CorrectCostEvent(context.Context, *gollmv1.CorrectCostEventRequest) (*gollmv1.CorrectCostEventResponse, error)
	ReconcileInvocation(context.Context, *gollmv1.ReconcileInvocationRequest) (*gollmv1.ReconcileInvocationResponse, error)
}

var costServiceDesc = grpc.ServiceDesc{
	ServiceName: "gollm.v1.CostService",
	HandlerType: (*costServicePeer)(nil),
	Methods: []grpc.MethodDesc{
		{MethodName: "GetInvocation", Handler: func(srv any, ctx context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			req := &gollmv1.GetInvocationRequest{}
			if err := decode(req); err != nil {
				return nil, err
			}
			return srv.(costServicePeer).GetInvocation(ctx, req)
		}},
		{MethodName: "CorrectCostEvent", Handler: func(srv any, ctx context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			req := &gollmv1.CorrectCostEventRequest{}
			if err := decode(req); err != nil {
				return nil, err
			}
			return srv.(costServicePeer).CorrectCostEvent(ctx, req)
		}},
		{MethodName: "ReconcileInvocation", Handler: func(srv any, ctx context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			req := &gollmv1.ReconcileInvocationRequest{}
			if err := decode(req); err != nil {
				return nil, err
			}
			return srv.(costServicePeer).ReconcileInvocation(ctx, req)
		}},
	},
}

func reporterIAM(t *testing.T) string {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"proof-%d","token_type":"Bearer","expires_in":1}`, n)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/oauth/token"
}

func managedReporterClient(t *testing.T, peer *reportPeer) ModelClient {
	t.Helper()
	addr := startGollmReporter(t, peer)
	cfg := testConfig(reporterIAM(t), secretFile(t, 0o600))
	cfg.GollmGRPCAddr = addr
	client, closeFn, err := DialManaged(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	return client
}

func externalReporterClient(t *testing.T, peer *reportPeer) ModelClient {
	t.Helper()
	bff := httptest.NewServer(reportHTTP(peer))
	t.Cleanup(bff.Close)
	cfg := directExternalConfig(reporterIAM(t), bff.URL, secretFile(t, 0o600))
	client, closeFn, err := DialExternal(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	return client
}

func startGollmReporter(t *testing.T, peer *reportPeer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	gollmv1.RegisterReporterServiceServer(srv, peer)
	srv.RegisterService(&costServiceDesc, peer)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return "http://" + lis.Addr().String()
}

func reportHTTP(peer *reportPeer) http.Handler {
	marshal := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}
	unmarshal := protojson.UnmarshalOptions{DiscardUnknown: false}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		md := metadata.Pairs("authorization", r.Header.Get("Authorization"), "idempotency-key", r.Header.Get("Idempotency-Key"))
		ctx := metadata.NewIncomingContext(r.Context(), md)
		var response proto.Message
		path := strings.TrimPrefix(r.URL.Path, "/v1/token-gateway")
		switch {
		case r.Method == http.MethodPost && path == "/invocations":
			req := &gollmv1.CreateInvocationRequest{}
			if err = unmarshal.Unmarshal(body, req); err == nil {
				response, err = peer.CreateInvocation(ctx, req)
			}
		case r.Method == http.MethodPost && path == "/events:batch":
			req := &gollmv1.BatchReportEventsRequest{}
			if err = unmarshal.Unmarshal(body, req); err == nil {
				response, err = peer.BatchReportEvents(ctx, req)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/invocations/"):
			req := &gollmv1.GetInvocationRequest{InvocationId: strings.TrimPrefix(path, "/invocations/")}
			response, err = peer.GetInvocation(ctx, req)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/invocations/") && strings.HasSuffix(path, "/usage-events"):
			req := &gollmv1.ReportUsageEventRequest{InvocationId: strings.TrimSuffix(strings.TrimPrefix(path, "/invocations/"), "/usage-events")}
			if err = unmarshal.Unmarshal(body, req); err == nil {
				response, err = peer.ReportUsageEvent(ctx, req)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/invocations/") && strings.HasSuffix(path, "/cost-events"):
			req := &gollmv1.ReportCostEventRequest{InvocationId: strings.TrimSuffix(strings.TrimPrefix(path, "/invocations/"), "/cost-events")}
			if err = unmarshal.Unmarshal(body, req); err == nil {
				response, err = peer.ReportCostEvent(ctx, req)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/invocations/") && strings.HasSuffix(path, "/late-events"):
			req := &gollmv1.ReportLateEventRequest{InvocationId: strings.TrimSuffix(strings.TrimPrefix(path, "/invocations/"), "/late-events")}
			if err = unmarshal.Unmarshal(body, req); err == nil {
				response, err = peer.ReportLateEvent(ctx, req)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/invocations/") && strings.HasSuffix(path, "/corrections"):
			req := &gollmv1.CorrectCostEventRequest{InvocationId: strings.TrimSuffix(strings.TrimPrefix(path, "/invocations/"), "/corrections")}
			if err = unmarshal.Unmarshal(body, req); err == nil {
				response, err = peer.CorrectCostEvent(ctx, req)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/invocations/") && strings.HasSuffix(path, ":reconcile"):
			itemID := strings.TrimSuffix(strings.TrimPrefix(path, "/invocations/"), ":reconcile")
			var input struct {
				Note string `json:"note"`
			}
			if err = json.Unmarshal(body, &input); err == nil {
				response, err = peer.ReconcileInvocation(ctx, &gollmv1.ReconcileInvocationRequest{ItemId: itemID, Note: input.Note})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err != nil {
			st := status.Convert(err)
			code := http.StatusServiceUnavailable
			switch st.Code() {
			case codes.InvalidArgument:
				code = http.StatusBadRequest
			case codes.Unauthenticated:
				code = http.StatusUnauthorized
			case codes.PermissionDenied:
				code = http.StatusForbidden
			case codes.NotFound:
				code = http.StatusNotFound
			case codes.AlreadyExists, codes.Aborted:
				code = http.StatusConflict
			case codes.FailedPrecondition:
				code = http.StatusPreconditionFailed
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			fmt.Fprintf(w, `{"code":%d,"reason":%q,"error":%q}`, code, st.Code().String(), st.Message())
			return
		}
		if response == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out, err := marshal.Marshal(response)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(out)
	})
}

func reporterFor(t *testing.T, client ModelClient) reporterContract {
	t.Helper()
	reporter, ok := client.(reporterContract)
	if !ok {
		t.Fatalf("%T has no Reporter boundary", client)
	}
	return reporter
}

func testMoney(amount string) *gollmv1.Money {
	return &gollmv1.Money{OriginalAmount: amount, OriginalCurrency: "CNY", ReportingAmount: amount, ReportingCurrency: "CNY", FxRate: "1.000", FxSource: "receipt-test", FxAt: timestamppb.New(time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC))}
}

func testOpen(id string) *gollmv1.CreateInvocationRequest {
	return &gollmv1.CreateInvocationRequest{Id: id, Attribution: &gollmv1.Attribution{RequestedModel: "fake/m1", UpstreamModel: "m1", ServedModel: "m1"}, ProviderRateCardId: "provider-card", TenantRateCardId: "tenant-card"}
}

func testUsage(receipt string) *gollmv1.UsageEventDraft {
	return &gollmv1.UsageEventDraft{ClientRef: "usage-client", UpstreamReceiptId: receipt, Kind: gollmv1.UsageKind_USAGE_KIND_MODEL, Quantities: []*gollmv1.Quantity{{Kind: "input", Unit: "tokens", Value: "11"}, {Kind: "output", Unit: "tokens", Value: "7"}}, Outcome: gollmv1.RequestOutcome_REQUEST_OUTCOME_SUCCESS, Provenance: gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL, OccurredAt: timestamppb.New(time.Date(2026, 12, 15, 4, 1, 0, 0, time.UTC))}
}

func testCost(usageID, amount string) *gollmv1.CostEventDraft {
	return &gollmv1.CostEventDraft{ClientRef: "cost-client", UsageEventId: usageID, Kind: gollmv1.CostKind_COST_KIND_ACTUAL, ProviderCost: testMoney(amount), TenantCharge: testMoney("2.000"), ProviderRateCardId: "provider-card", TenantRateCardId: "tenant-card", ChannelMultiplier: "1.250", Provenance: gollmv1.CostProvenance_COST_PROVENANCE_RECEIPT_ACTUAL}
}

func TestTokenGatewayReporterOpenUsageAndImmediate(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			peer := &reportPeer{}
			var client ModelClient
			if mode == "managed" {
				client = managedReporterClient(t, peer)
			} else {
				client = externalReporterClient(t, peer)
			}
			reporter := reporterFor(t, client)
			invocationID := "inv_magpie_0123456789abcdef0123456789abcdef"
			id, err := reporter.Open(context.Background(), testOpen(invocationID), "open-key")
			if err != nil || id != invocationID {
				t.Fatalf("Open id=%q err=%v", id, err)
			}
			usage, err := reporter.ReportUsage(context.Background(), id, testUsage("receipt-1"), "usage-key")
			if err != nil || usage.GetEvent().GetId() != "ue_1" || usage.GetDuplicate() {
				t.Fatalf("ReportUsage=%v err=%v", usage, err)
			}
			cost, err := reporter.ReportCost(context.Background(), id, testCost("ue_1", "1.500"), "actual-key")
			if err != nil || cost.GetEvent().GetId() != "ce_1" || cost.GetDuplicate() {
				t.Fatalf("ReportCost=%v err=%v", cost, err)
			}
			if got := cost.GetEvent().GetProviderCost().GetOriginalAmount(); got != "1.500" {
				t.Fatalf("provider exact amount = %q", got)
			}
			if got := cost.GetEvent().GetTenantCharge().GetFxRate(); got != "1.000" {
				t.Fatalf("tenant FX = %q", got)
			}
		})
	}
}

func TestTokenGatewayReporterLateStates(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		for _, state := range []string{"applied", "pending", "ledger_only"} {
			t.Run(mode+"/"+state, func(t *testing.T) {
				peer := &reportPeer{lateState: state}
				var client ModelClient
				if mode == "managed" {
					client = managedReporterClient(t, peer)
				} else {
					client = externalReporterClient(t, peer)
				}
				reporter := reporterFor(t, client)
				ack, err := reporter.ReportLate(context.Background(), &gollmv1.ReportLateEventRequest{InvocationId: "inv_magpie_0123456789abcdef0123456789abcdef", BudgetPoolId: "pool-1", Event: testCost("ue_1", "1.500")}, "actual-key")
				if err != nil {
					t.Fatalf("ReportLate persisted state %q returned error: %v", state, err)
				}
				if ack.GetCounterState() != state || ack.GetEvent().GetUsageEventId() != "ue_1" {
					t.Fatalf("late ack = %+v", ack)
				}
			})
		}
	}
}

func TestTokenGatewayReporterBatchCorrectionReconcileRead(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			peer := &reportPeer{}
			var client ModelClient
			if mode == "managed" {
				client = managedReporterClient(t, peer)
			} else {
				client = externalReporterClient(t, peer)
			}
			reporter := reporterFor(t, client)
			id := "inv_magpie_0123456789abcdef0123456789abcdef"
			batch, err := reporter.Batch(context.Background(), &gollmv1.BatchReportEventsRequest{InvocationId: id, Usage: []*gollmv1.UsageEventDraft{testUsage("receipt-b1"), testUsage("receipt-b2")}, Costs: []*gollmv1.CostEventDraft{testCost("usage-client", "1.500")}}, "batch-key")
			if err != nil || len(batch.GetUsage()) != 2 || len(batch.GetCosts()) != 1 || batch.GetDuplicates() != 1 {
				t.Fatalf("Batch=%v err=%v", batch, err)
			}
			if batch.GetUsage()[0].GetUpstreamReceiptId() != "receipt-b1" || batch.GetUsage()[1].GetUpstreamReceiptId() != "receipt-b2" || batch.GetCosts()[0].GetUsageEventId() != "usage-client" {
				t.Fatalf("batch order/client_ref changed: %+v", batch)
			}
			correction, err := reporter.Correct(context.Background(), &gollmv1.CorrectCostEventRequest{InvocationId: id, OriginalEventId: "ce_1", Replacement: &gollmv1.CostEvent{ProviderCost: testMoney("2.000"), TenantCharge: testMoney("2.500"), ChannelMultiplier: "1.250", Provenance: gollmv1.CostProvenance_COST_PROVENANCE_RECEIPT_ACTUAL}}, "correction-key")
			if err != nil || correction.GetReversal().GetId() != "ce_reversal" || correction.GetReplacement().GetId() != "ce_replacement" || correction.GetImpact().GetNetProviderDelta() != "0.500" {
				t.Fatalf("Correct=%v err=%v", correction, err)
			}
			reconciled, err := reporter.Reconcile(context.Background(), &gollmv1.ReconcileInvocationRequest{ItemId: "ri_missing_" + id, Note: "receipt checked"}, "reconcile-key")
			if err != nil || reconciled.GetItem().GetStatus() != "resolved" || reconciled.GetItem().GetItemId() != "ri_missing_"+id {
				t.Fatalf("Reconcile=%v err=%v", reconciled, err)
			}
			receipt, err := reporter.Get(context.Background(), id)
			if err != nil || receipt.GetInvocation().GetId() != id || len(receipt.GetUsage()) != 1 || len(receipt.GetCosts()) != 1 || receipt.GetCosts()[0].GetProviderCost().GetReportingAmount() != "1.500" {
				t.Fatalf("Get=%v err=%v", receipt, err)
			}
		})
	}
}

func TestTokenGatewayReporterReplayConflictAndIdentity(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			peer := &reportPeer{}
			var client ModelClient
			if mode == "managed" {
				client = managedReporterClient(t, peer)
			} else {
				client = externalReporterClient(t, peer)
			}
			reporter := reporterFor(t, client)
			id := "inv_magpie_0123456789abcdef0123456789abcdef"
			if _, err := reporter.ReportUsage(context.Background(), id, testUsage("receipt-replay"), "usage-replay"); err != nil {
				t.Fatal(err)
			}
			replay, err := reporter.ReportUsage(context.Background(), id, testUsage("receipt-replay"), "usage-replay")
			if err != nil || !replay.GetDuplicate() || replay.GetEvent().GetId() != "ue_1" {
				t.Fatalf("refreshed-proof replay=%v err=%v", replay, err)
			}
			changed := testUsage("receipt-changed")
			if _, err := reporter.ReportUsage(context.Background(), id, changed, "usage-replay"); err == nil {
				t.Fatal("changed body under the stable key succeeded")
			} else if refusal, ok := err.(*Refusal); !ok || refusal.Status != http.StatusConflict {
				t.Fatalf("changed-body error = %#v, want 409 Refusal", err)
			}
			peer.mu.Lock()
			calls := append([]reportCall(nil), peer.calls...)
			peer.mu.Unlock()
			if len(calls) < 2 || calls[0].authorization[0] == calls[1].authorization[0] {
				t.Fatalf("proof did not refresh across replay: %+v", calls)
			}
			for _, call := range calls[:2] {
				if len(call.authorization) != 1 || len(call.key) != 1 || call.key[0] != "usage-replay" {
					t.Fatalf("write identity headers = %+v", call)
				}
			}
			if _, err := reporter.Get(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			peer.mu.Lock()
			last := peer.calls[len(peer.calls)-1]
			peer.mu.Unlock()
			if last.method != "get" || len(last.key) != 0 {
				t.Fatalf("operational read carried a write key: %+v", last)
			}
		})
	}
}

func TestTokenGatewayReporterRejectsSensitiveFields(t *testing.T) {
	for _, mode := range []string{"managed", "external"} {
		t.Run(mode, func(t *testing.T) {
			peer := &reportPeer{}
			var client ModelClient
			if mode == "managed" {
				client = managedReporterClient(t, peer)
			} else {
				client = externalReporterClient(t, peer)
			}
			reporter := reporterFor(t, client)
			id := "inv_magpie_0123456789abcdef0123456789abcdef"
			badOpen := testOpen(id)
			badOpen.Attribution.Principal = "user:local"
			if _, err := reporter.Open(context.Background(), badOpen, "bad-open"); err == nil {
				t.Fatal("Open accepted caller identity")
			}
			badUsage := testUsage("receipt")
			badUsage.ChannelKeyId = "local-key-name"
			if _, err := reporter.ReportUsage(context.Background(), id, badUsage, "bad-usage"); err == nil {
				t.Fatal("ReportUsage accepted a local key name")
			}
			badCost := testCost("ue_1", "1.500")
			badCost.ChannelKeyFingerprintSnapshot = "local-fingerprint"
			if _, err := reporter.ReportCost(context.Background(), id, badCost, "bad-cost"); err == nil {
				t.Fatal("ReportCost accepted a local key fingerprint")
			}
			if _, err := reporter.Correct(context.Background(), &gollmv1.CorrectCostEventRequest{InvocationId: id, OriginalEventId: "ce_1", Replacement: &gollmv1.CostEvent{Id: "server-owned", ProviderCost: testMoney("1.500")}}, "bad-correction"); err == nil {
				t.Fatal("Correct accepted a server-owned replacement ID")
			}
			peer.mu.Lock()
			calls := len(peer.calls)
			peer.mu.Unlock()
			if calls != 0 {
				t.Fatalf("sensitive drafts reached the peer %d times", calls)
			}
		})
	}
}
