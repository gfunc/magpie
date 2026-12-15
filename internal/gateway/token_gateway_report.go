package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/tokengateway"
	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Server) openTrackedUnary(ctx context.Context, providerID, model string) (tokengateway.Operation, error) {
	return (tokengateway.Observer{Reporter: s.tokenGatewayReporter}).Open(ctx, &gollmv1.CreateInvocationRequest{Attribution: &gollmv1.Attribution{RequestedModel: providerID + "/" + model, UpstreamModel: model}})
}

const (
	reportOperationHeader = "X-Magpie-Report-Operation"
	reportUsageHeader     = "X-Magpie-Report-Usage"
	reportModelUsage      = gollmv1.UsageKind_USAGE_KIND_MODEL
)

const maxTrackedReply = 256 << 20

func reportCorrelationCaller(r *http.Request) bool {
	return ownCaller(r) || access.Caller(r.Context()).Admin == access.AdminAny
}

type trackedRefusal int32

const (
	trackedRequestStream trackedRefusal = iota + 1
	trackedReplyStream
	trackedReplyTooLarge
)

var (
	errTrackedStream   = errors.New("tracked provider streaming is not supported in this build")
	errVendorStream    = errors.New("tracked unary provider returned a stream")
	errTrackedReplyCap = errors.New("tracked unary reply exceeds the size limit")
)

type trackedUnary struct {
	ctx       context.Context
	operation tokengateway.Operation
	provider  string
	model     string
	answered  atomic.Bool
	rejected  atomic.Int32
}

func (s *Server) startTrackedUnary(ctx context.Context, p, model string, streaming bool) (*trackedUnary, error) {
	if !s.tokenGatewayReportIDs[p] {
		return nil, nil
	}
	if streaming {
		return nil, errTrackedStream
	}
	operation, err := s.openTrackedUnary(ctx, p, model)
	if err != nil {
		return nil, err
	}
	return &trackedUnary{ctx: ctx, operation: operation, provider: p, model: model}, nil
}

type trackedUnaryWriter struct {
	*trackedUnary
	next        http.ResponseWriter
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
	own         bool
}

func (s *Server) beginTrackedUnary(w http.ResponseWriter, r *http.Request, p, model string, streaming bool) (*trackedUnaryWriter, error) {
	call, err := s.startTrackedUnary(r.Context(), p, model, streaming)
	if call == nil {
		return nil, err
	}
	return &trackedUnaryWriter{trackedUnary: call, next: w, header: w.Header().Clone(), status: http.StatusOK, own: reportCorrelationCaller(r)}, nil
}

type trackedUnaryKey struct{}

func (w *trackedUnaryWriter) vendorContext(ctx context.Context) context.Context {
	if w == nil {
		return ctx
	}
	return w.trackedUnary.vendorContext(ctx)
}

func (c *trackedUnary) vendorContext(ctx context.Context) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, trackedUnaryKey{}, c)
}

func trackedVendor(ctx context.Context, providerID string) *trackedUnary {
	if c, _ := ctx.Value(trackedUnaryKey{}).(*trackedUnary); c != nil && c.provider == providerID {
		return c
	}
	return nil
}

func (c *trackedUnary) allows(providerID, model string) bool {
	return c.provider == providerID && c.model == model
}

func (w *trackedUnary) checkVendorRequest(streaming bool) error {
	if w == nil {
		return nil
	}
	if w.rejected.Load() != 0 || streaming {
		w.rejected.CompareAndSwap(0, int32(trackedRequestStream))
		return errTrackedStream
	}
	return nil
}

func trackedStartError(err error) (int, string) {
	if errors.Is(err, errTrackedStream) {
		return http.StatusBadRequest, errTrackedStream.Error()
	}
	return reportStatus(err), "token gateway reporting denied"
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
	if len(body) > maxTrackedReply-w.body.Len() {
		w.rejected.CompareAndSwap(0, int32(trackedReplyTooLarge))
		return 0, errTrackedReplyCap
	}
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

func (w *trackedUnaryWriter) replaceReply(proto provider.Protocol, status int, message string) {
	w.header = w.next.Header().Clone()
	w.header.Del("Content-Length")
	w.header.Del("Content-Encoding")
	w.body.Reset()
	w.wroteHeader = false
	writeError(w, proto, status, message)
}

func (w *trackedUnaryWriter) finish(call *Call, kind gollmv1.UsageKind, inputUnit string) {
	if w == nil {
		return
	}
	var usageID string
	defer func() {
		w.header.Del(reportOperationHeader)
		w.header.Del(reportUsageHeader)
		if w.own && (w.rejected.Load() != int32(trackedRequestStream) || w.answered.Load()) {
			w.header.Set(reportOperationHeader, w.operation.OperationID)
			if usageID != "" {
				w.header.Set(reportUsageHeader, usageID)
			}
		}
		w.release()
	}()
	switch trackedRefusal(w.rejected.Load()) {
	case trackedRequestStream:
		w.replaceReply(call.From, http.StatusBadRequest, errTrackedStream.Error())
		return
	case trackedReplyStream:
		w.replaceReply(call.From, http.StatusBadGateway, errVendorStream.Error())
		return
	case trackedReplyTooLarge:
		w.replaceReply(call.From, http.StatusBadGateway, errTrackedReplyCap.Error())
		return
	}
	ack, err := w.commit(call, kind, inputUnit)
	if err != nil {
		w.replaceReply(call.From, http.StatusServiceUnavailable, "token gateway reporting unavailable")
		return
	}
	usageID = ack.UsageID
}

func (c *trackedUnary) commit(call *Call, kind gollmv1.UsageKind, inputUnit string) (tokengateway.ReportAck, error) {
	if c == nil || !c.answered.Load() || c.rejected.Load() != 0 {
		return tokengateway.ReportAck{}, nil
	}
	return c.operation.ReportUsage(c.ctx, measuredDraft(call, kind, inputUnit))
}

func measuredDraft(call *Call, kind gollmv1.UsageKind, inputUnit string) *gollmv1.UsageEventDraft {
	u := call.Usage.billed()
	draft := &gollmv1.UsageEventDraft{Kind: kind, Outcome: gollmv1.RequestOutcome_REQUEST_OUTCOME_SUCCESS,
		Provenance: gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL, OccurredAt: timestamppb.New(call.Time)}
	if call.Status < 200 || call.Status >= 300 {
		draft.Outcome = gollmv1.RequestOutcome_REQUEST_OUTCOME_ERROR
	}
	if u.Input == 0 && u.Output == 0 && u.CacheRead == 0 && u.CacheWrite == 0 && u.CacheWrite1h == 0 && u.Reasoning == 0 {
		draft.Quantities = []*gollmv1.Quantity{{Kind: "request", Unit: "request", Value: "1"}}
		return draft
	}
	if inputUnit == "" {
		inputUnit = "tokens"
	}
	draft.Quantities = []*gollmv1.Quantity{
		{Kind: "input", Unit: inputUnit, Value: strconv.Itoa(u.Input)},
		{Kind: "output", Unit: "tokens", Value: strconv.Itoa(u.Output)},
	}
	for _, q := range []struct {
		kind  string
		value int
	}{{"cache_read", u.CacheRead}, {"cache_write", u.CacheWrite}, {"cache_write_1h", u.CacheWrite1h}, {"reasoning", u.Reasoning}} {
		if q.value != 0 {
			draft.Quantities = append(draft.Quantities, &gollmv1.Quantity{Kind: q.kind, Unit: "tokens", Value: strconv.Itoa(q.value)})
		}
	}
	return draft
}

func (w *trackedUnary) checkVendorReply(res *http.Response, err error) (*http.Response, error) {
	if w == nil || err != nil || res == nil {
		return res, err
	}
	w.answered.Store(true)
	if res.Body == nil {
		return res, nil
	}
	media, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	media = strings.ToLower(strings.TrimSpace(media))
	streaming := media == "text/event-stream" || media == "application/x-ndjson" || media == "application/json-seq"
	if !streaming && res.StatusCode >= 200 && res.StatusCode < 300 && (media == "" || media == "application/octet-stream" || strings.Contains(media, "json")) {
		body := bufio.NewReader(res.Body)
		head, _ := body.Peek(16)
		streaming = eventsStart(bytes.TrimSpace(head))
		if !streaming {
			res.Body = struct {
				io.Reader
				io.Closer
			}{body, res.Body}
		}
	}
	if streaming {
		res.Body.Close()
		w.rejected.CompareAndSwap(0, int32(trackedReplyStream))
		return nil, errVendorStream
	}
	return res, nil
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
	if reportCorrelationCaller(r) {
		w.Header().Set(reportOperationHeader, operation.OperationID)
		w.Header().Set(reportUsageHeader, ack.UsageID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": count})
}
