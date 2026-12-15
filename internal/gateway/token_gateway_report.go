package gateway

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/tokengateway"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Server) openTrackedUnary(ctx context.Context, providerID, model string) (tokengateway.Operation, error) {
	return (tokengateway.Observer{Reporter: s.tokenGatewayReporter}).Open(ctx, &gollmv1.CreateInvocationRequest{Attribution: &gollmv1.Attribution{RequestedModel: providerID + "/" + model, UpstreamModel: model}})
}

type trackedUnaryWriter struct {
	next        http.ResponseWriter
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
}

func newTrackedUnaryWriter(next http.ResponseWriter) *trackedUnaryWriter {
	return &trackedUnaryWriter{next: next, header: next.Header().Clone(), status: http.StatusOK}
}

func (w *trackedUnaryWriter) Header() http.Header { return w.header }

func (w *trackedUnaryWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
}

func (w *trackedUnaryWriter) Write(body []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(body)
}

func (w *trackedUnaryWriter) release() {
	for name := range w.next.Header() {
		delete(w.next.Header(), name)
	}
	for name, values := range w.header {
		w.next.Header()[name] = append([]string(nil), values...)
	}
	w.next.WriteHeader(w.status)
	_, _ = w.next.Write(w.body.Bytes())
}

func (w *trackedUnaryWriter) replaceWithReportError(operationID string, own bool) {
	w.header = make(http.Header)
	w.header.Set("Content-Type", "application/json")
	if own {
		w.header.Set("X-Magpie-Report-Operation", operationID)
	}
	w.status = http.StatusServiceUnavailable
	w.body.Reset()
	w.body.WriteString(`{"error":{"message":"token gateway reporting unavailable","type":"api_error"}}`)
}

func (w *trackedUnaryWriter) commitUsage(ctx context.Context, operation tokengateway.Operation, call *Call, own bool) {
	if own {
		w.header.Set("X-Magpie-Report-Operation", operation.OperationID)
	}
	if call.To == "" {
		return
	}
	usage := call.Usage.billed()
	draft := &gollmv1.UsageEventDraft{
		Kind: gollmv1.UsageKind_USAGE_KIND_MODEL,
		Quantities: []*gollmv1.Quantity{
			{Kind: "input", Unit: "tokens", Value: strconv.Itoa(usage.Input)},
			{Kind: "output", Unit: "tokens", Value: strconv.Itoa(usage.Output)},
		},
		Outcome:    gollmv1.RequestOutcome_REQUEST_OUTCOME_SUCCESS,
		Provenance: gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL,
		OccurredAt: timestamppb.New(call.Time),
	}
	if call.Status >= 400 {
		draft.Outcome = gollmv1.RequestOutcome_REQUEST_OUTCOME_ERROR
	}
	for _, quantity := range []struct {
		kind  string
		value int
	}{
		{kind: "cache_read", value: usage.CacheRead},
		{kind: "cache_write", value: usage.CacheWrite},
		{kind: "cache_write_1h", value: usage.CacheWrite1h},
		{kind: "reasoning", value: usage.Reasoning},
	} {
		if quantity.value != 0 {
			draft.Quantities = append(draft.Quantities, &gollmv1.Quantity{Kind: quantity.kind, Unit: "tokens", Value: strconv.Itoa(quantity.value)})
		}
	}
	ack, err := operation.ReportUsage(ctx, draft)
	if err != nil {
		w.replaceWithReportError(operation.OperationID, own)
		return
	}
	if own {
		w.header.Set("X-Magpie-Report-Usage", ack.UsageID)
	}
}

func reportStatus(err error) int {
	var refusal *tokengateway.Refusal
	if errors.As(err, &refusal) {
		return refusal.Status
	}
	return http.StatusServiceUnavailable
}

func (s *Server) countTokenGateway(w http.ResponseWriter, r *http.Request, body []byte, modelID string) {
	req, err := parseAnthropic(body)
	if err != nil {
		writeError(w, provider.Anthropic, http.StatusBadRequest, err.Error())
		return
	}
	count := estimate(req)
	occurredAt := time.Now()
	operation, err := s.openTrackedUnary(r.Context(), "token-gateway", modelID)
	if err != nil {
		writeError(w, provider.Anthropic, reportStatus(err), "token gateway reporting denied")
		return
	}
	ack, err := operation.ReportUsage(r.Context(), &gollmv1.UsageEventDraft{
		Kind:       gollmv1.UsageKind_USAGE_KIND_INTERNAL,
		Quantities: []*gollmv1.Quantity{{Kind: "request", Unit: "request", Value: "1"}},
		Outcome:    gollmv1.RequestOutcome_REQUEST_OUTCOME_SUCCESS,
		Provenance: gollmv1.UsageProvenance_USAGE_PROVENANCE_INTERNAL,
		OccurredAt: timestamppb.New(occurredAt),
	})
	if err != nil {
		writeError(w, provider.Anthropic, reportStatus(err), "token gateway reporting denied")
		return
	}
	if ownCaller(r) {
		w.Header().Set("X-Magpie-Report-Operation", operation.OperationID)
		w.Header().Set("X-Magpie-Report-Usage", ack.UsageID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": count})
}
