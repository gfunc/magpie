package tokengateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTokenGatewayReviewOpaqueIDs(t *testing.T) {
	peer := &reportPeer{}
	client := reporterFor(t, externalReporterClient(t, peer))
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		max  int
		call func(string) error
	}{
		{"invocation", 126, func(id string) error {
			ack, err := client.Get(ctx, id)
			if err == nil && ack.GetInvocation().GetId() != id {
				t.Errorf("Get returned %q for %q", ack.GetInvocation().GetId(), id)
			}
			return err
		}},
		{"item", 137, func(id string) error {
			ack, err := client.Reconcile(ctx, &gollmv1.ReconcileInvocationRequest{ItemId: id}, "resolve-"+id)
			if err == nil && ack.GetItem().GetItemId() != id {
				t.Errorf("Reconcile returned %q for %q", ack.GetItem().GetItemId(), id)
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, bad := range []string{"", ".abc", "..", "_id", "-id", "a/b", "a%2Fb", "a b", "ä", strings.Repeat("a", tc.max+1)} {
				t.Run("invalid_"+bad, func(t *testing.T) {
					before := peer.callCount()
					err := tc.call(bad)
					if err == nil || peer.callCount() != before {
						t.Errorf("%s id %q: error=%v, outbound calls=%d; want local refusal", tc.name, bad, err, peer.callCount()-before)
					}
				})
			}
			for _, good := range []string{"a", "A-b.c_7", "7" + strings.Repeat("a", tc.max-1)} {
				if err := tc.call(good); err != nil {
					t.Errorf("%s id %q rejected: %v", tc.name, good, err)
				}
			}
		})
	}
}

func TestTokenGatewayReviewExternalWritesRequireKey(t *testing.T) {
	var proofCalls, bffCalls atomic.Int64
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proofCalls.Add(1)
		io.WriteString(w, `{"access_token":"test-proof","token_type":"Bearer","expires_in":120}`)
	}))
	t.Cleanup(iam.Close)
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bffCalls.Add(1)
		reportHTTP(&reportPeer{}).ServeHTTP(w, r)
	}))
	t.Cleanup(bff.Close)
	cfg := directExternalConfig(iam.URL+"/oauth/token", bff.URL, secretFile(t, 0o600))
	model, closeFn, err := DialExternal(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	client := model.(*externalClient)
	ctx := t.Context()
	const id = "inv_1"
	cost := testCost("ue_1", "1.500")
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"open", func() error { _, err := client.Open(ctx, testOpen(id), ""); return err }},
		{"usage", func() error { _, err := client.ReportUsage(ctx, id, testUsage("receipt"), ""); return err }},
		{"cost", func() error { _, err := client.ReportCost(ctx, id, cost, ""); return err }},
		{"late", func() error {
			_, err := client.ReportLate(ctx, &gollmv1.ReportLateEventRequest{InvocationId: id, Event: cost}, "")
			return err
		}},
		{"batch", func() error {
			_, err := client.Batch(ctx, &gollmv1.BatchReportEventsRequest{InvocationId: id, Costs: []*gollmv1.CostEventDraft{cost}}, "")
			return err
		}},
		{"correct", func() error { _, err := client.Correct(ctx, reviewCorrection(id), ""); return err }},
		{"reconcile", func() error {
			_, err := client.Reconcile(ctx, &gollmv1.ReconcileInvocationRequest{ItemId: "ri_1"}, "")
			return err
		}},
		{"reportBytes", func() error {
			return client.reportBytes(ctx, "/invocations/ri_1:reconcile", []byte(`{}`), &gollmv1.ReconcileInvocationResponse{}, "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeProof, beforeBFF := proofCalls.Load(), bffCalls.Load()
			err := tc.call()
			if err == nil || !strings.Contains(err.Error(), "invalid idempotency key") || proofCalls.Load() != beforeProof || bffCalls.Load() != beforeBFF {
				t.Errorf("empty write key: error=%v, IAM=%d, BFF=%d; want local rejection without I/O", err, proofCalls.Load()-beforeProof, bffCalls.Load()-beforeBFF)
			}
		})
	}
	if ack, err := client.Get(ctx, id); err != nil || ack.GetInvocation().GetId() != id {
		t.Errorf("keyless operational read returned %v, error=%v", ack, err)
	}
}

func TestTokenGatewayReviewCostTracks(t *testing.T) {
	for mode, dial := range map[string]func(*testing.T, *reportPeer) ModelClient{"managed": managedReporterClient, "external": externalReporterClient} {
		t.Run(mode, func(t *testing.T) {
			peer := &reportPeer{}
			client := reporterFor(t, dial(t, peer))
			for _, tc := range []struct {
				name, providerAmount, tenantAmount, multiplier string
				late, reject                                   bool
				change                                         func(*gollmv1.CostEventDraft)
			}{
				{name: "zero_provider", providerAmount: "0.000", tenantAmount: "2.000", multiplier: "1.250"},
				{name: "zero_tenant", providerAmount: "1.500", tenantAmount: "0", multiplier: "0"},
				{name: "unset_multiplier", providerAmount: "1.500", tenantAmount: "2.000"},
				{name: "late_unset_multiplier", providerAmount: "1.500", tenantAmount: "2.000", late: true},
				{name: "both_zero", providerAmount: "0.00", tenantAmount: "0", multiplier: "1", reject: true},
				{name: "late_zero_provider", providerAmount: "0", tenantAmount: "2.000", multiplier: "1", late: true, reject: true},
				{name: "late_negative_provider", providerAmount: "-1", tenantAmount: "2.000", multiplier: "1", late: true, reject: true},
				{name: "negative_multiplier", providerAmount: "1.500", tenantAmount: "2.000", multiplier: "-0.125", reject: true},
				{name: "invalid_multiplier", providerAmount: "1.500", tenantAmount: "2.000", multiplier: "1e0", reject: true},
				{name: "missing_track", providerAmount: "1.500", tenantAmount: "2.000", multiplier: "1", reject: true, change: func(d *gollmv1.CostEventDraft) { d.TenantCharge = nil }},
				{name: "invalid_fx", providerAmount: "1.500", tenantAmount: "2.000", multiplier: "1", reject: true, change: func(d *gollmv1.CostEventDraft) { d.ProviderCost.FxRate = "0" }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					draft := testCost("ue_1", tc.providerAmount)
					draft.TenantCharge, draft.ChannelMultiplier = testMoney(tc.tenantAmount), tc.multiplier
					if tc.change != nil {
						tc.change(draft)
					}
					before := peer.callCount()
					const id = "inv_1"
					var event *gollmv1.CostEvent
					var err error
					if tc.late {
						ack, e := client.ReportLate(t.Context(), &gollmv1.ReportLateEventRequest{InvocationId: id, Event: draft}, tc.name)
						event, err = ack.GetEvent(), e
					} else {
						ack, e := client.ReportCost(t.Context(), id, draft, tc.name)
						event, err = ack.GetEvent(), e
					}
					if tc.reject {
						if err == nil || peer.callCount() != before {
							t.Errorf("invalid cost: error=%v and %d outbound calls, want local rejection", err, peer.callCount()-before)
						}
						return
					}
					if err != nil || peer.callCount() != before+1 || !proto.Equal(event.GetProviderCost(), draft.ProviderCost) || !proto.Equal(event.GetTenantCharge(), draft.TenantCharge) || event.GetChannelMultiplier() != tc.multiplier {
						t.Errorf("valid actual with provider=%q, tenant=%q, multiplier=%q: event=%v error=%v", tc.providerAmount, tc.tenantAmount, tc.multiplier, event, err)
					}
				})
			}
		})
	}
}

func reviewCorrection(id string) *gollmv1.CorrectCostEventRequest {
	return &gollmv1.CorrectCostEventRequest{InvocationId: id, OriginalEventId: "ce_1", Replacement: &gollmv1.CostEvent{
		ProviderCost: testMoney("1.500"), TenantCharge: testMoney("2.000"), ChannelMultiplier: "1.250",
		Provenance: gollmv1.CostProvenance_COST_PROVENANCE_RECEIPT_ACTUAL,
	}}
}

func TestTokenGatewayReviewCorrectionInvocation(t *testing.T) {
	for mode, dial := range map[string]func(*testing.T, *reportPeer) ModelClient{"managed": managedReporterClient, "external": externalReporterClient} {
		t.Run(mode, func(t *testing.T) {
			peer := &reportPeer{}
			client := reporterFor(t, dial(t, peer))
			const id = "inv_1"
			absent, err := client.Correct(t.Context(), reviewCorrection(id), "matching")
			if err != nil {
				t.Fatalf("omitted replacement id: %v", err)
			}
			req := reviewCorrection(id)
			req.Replacement.InvocationId = id
			matching, err := client.Correct(t.Context(), req, "matching")
			if err != nil || !proto.Equal(matching, absent) || matching.GetReplacement().GetInvocationId() != id || req.Replacement.InvocationId != id {
				t.Errorf("matching replacement id did not replay as the path id: reply=%v error=%v", matching, err)
			}
			for field, set := range map[string]func(*gollmv1.CostEvent){
				"mismatched_invocation_id": func(e *gollmv1.CostEvent) { e.InvocationId = "inv_other" },
				"id":                       func(e *gollmv1.CostEvent) { e.Id = "ce_provider" },
				"reporter_principal":       func(e *gollmv1.CostEvent) { e.ReporterPrincipal = "app:99" },
				"idempotency_key":          func(e *gollmv1.CostEvent) { e.IdempotencyKey = "body-key" },
				"create_time":              func(e *gollmv1.CostEvent) { e.CreateTime = timestamppb.Now() },
				"reverses_event_id":        func(e *gollmv1.CostEvent) { e.ReversesEventId = "ce_1" },
				"correction_id":            func(e *gollmv1.CostEvent) { e.CorrectionId = "corr_1" },
				"usage_event_id":           func(e *gollmv1.CostEvent) { e.UsageEventId = "ue_1" },
				"kind":                     func(e *gollmv1.CostEvent) { e.Kind = gollmv1.CostKind_COST_KIND_REPLACEMENT },
			} {
				t.Run(field, func(t *testing.T) {
					bad := reviewCorrection(id)
					set(bad.Replacement)
					before := peer.callCount()
					if _, err := client.Correct(t.Context(), bad, field); err == nil || peer.callCount() != before {
						t.Errorf("correction accepted %s or sent it upstream: %v", field, err)
					}
				})
			}
		})
	}
}

func TestTokenGatewayManagedCorrectionReplaysLegacyWire(t *testing.T) {
	const id, key = "inv_legacy", "persisted-correction-key"
	legacy := reviewCorrection(id)
	stored := &gollmv1.CorrectCostEventResponse{Replacement: &gollmv1.CostEvent{Id: "ce_legacy", InvocationId: id}}
	peer := &reportPeer{}
	peer.commit("correct", key, legacy, stored)
	client := reporterFor(t, managedReporterClient(t, peer))
	for i, tc := range []struct{ name, replacementID string }{{"omitted", ""}, {"matching", id}} {
		t.Run(tc.name, func(t *testing.T) {
			request := reviewCorrection(id)
			request.Replacement.InvocationId = tc.replacementID
			response, err := client.Correct(t.Context(), request, key)
			if err != nil || !proto.Equal(response, stored) {
				t.Errorf("correction did not replay the stored result: %v", err)
			}
			if request.Replacement.InvocationId != tc.replacementID {
				t.Error("correction modified the caller's request")
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if len(peer.calls) != i+1 {
				t.Fatalf("received %d correction RPCs, want %d", len(peer.calls), i+1)
			}
			last := peer.calls[i]
			wire := last.request.(*gollmv1.CorrectCostEventRequest)
			if !proto.Equal(wire, legacy) || len(last.key) != 1 || last.key[0] != key {
				t.Errorf("wire replacement invocation_id=%q, want omitted and the legacy request under the same key", wire.GetReplacement().GetInvocationId())
			}
		})
	}
}

func TestTokenGatewayReviewMeasuredProvenance(t *testing.T) {
	peer := &reportPeer{}
	client := reporterFor(t, externalReporterClient(t, peer))
	for _, tc := range []struct {
		name     string
		value    gollmv1.UsageProvenance
		internal bool
		valid    bool
	}{
		{"provider_actual", gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL, false, true},
		{"receipt_actual", gollmv1.UsageProvenance_USAGE_PROVENANCE_RECEIPT_ACTUAL, false, true},
		{"internal", gollmv1.UsageProvenance_USAGE_PROVENANCE_INTERNAL, true, true},
		{"internal_on_model", gollmv1.UsageProvenance_USAGE_PROVENANCE_INTERNAL, false, false},
		{"actual_on_internal", gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL, true, false},
		{"unspecified", gollmv1.UsageProvenance_USAGE_PROVENANCE_UNSPECIFIED, false, false},
		{"estimate", gollmv1.UsageProvenance_USAGE_PROVENANCE_ESTIMATE, false, false},
		{"gateway_estimated", gollmv1.UsageProvenance_USAGE_PROVENANCE_GATEWAY_ESTIMATED, false, false},
		{"adjustment", gollmv1.UsageProvenance_USAGE_PROVENANCE_ADJUSTMENT, false, false},
		{"unknown_enum", gollmv1.UsageProvenance(99), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := testUsage(tc.name)
			draft.Provenance = tc.value
			if tc.internal {
				draft.Kind = gollmv1.UsageKind_USAGE_KIND_INTERNAL
				draft.Quantities = []*gollmv1.Quantity{{Kind: "request", Unit: "request", Value: "1"}}
			}
			before := peer.callCount()
			ack, err := client.ReportUsage(t.Context(), "inv_1", draft, tc.name)
			if tc.valid {
				if err != nil || peer.callCount() != before+1 || ack.GetEvent().GetProvenance() != tc.value {
					t.Errorf("measured provenance %s: reply=%v error=%v", tc.name, ack, err)
				}
			} else if err == nil || peer.callCount() != before {
				t.Errorf("unmeasured provenance %s: error=%v, outbound calls=%d; want local refusal", tc.name, err, peer.callCount()-before)
			}
		})
	}
}

func (p *reportPeer) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}
