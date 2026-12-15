package tokengateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func (c *externalClient) report(ctx context.Context, method, path string, input, output proto.Message, key string) error {
	if key != "" {
		if err := validateWriteKey(key); err != nil {
			return err
		}
	}
	var body []byte
	var err error
	if input != nil {
		body, err = (protojson.MarshalOptions{UseProtoNames: true}).Marshal(input)
		if err != nil {
			return errors.New("tokengateway: encode report")
		}
	}
	resp, err := c.do(ctx, method, path, body, key)
	if err != nil {
		return err
	}
	responseBody, err := readExternalBody(resp)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return externalReportRefusal(resp.StatusCode, responseBody)
	}
	if output != nil {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(responseBody, output); err != nil {
			return errors.New("tokengateway: invalid report reply")
		}
	}
	return nil
}

func externalReportRefusal(code int, body []byte) error {
	refusal := &Refusal{Status: code, Message: string(body)}
	var wire struct {
		Reason  string `json:"reason"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &wire) == nil {
		refusal.Reason = wire.Reason
		if wire.Error != "" {
			refusal.Message = wire.Error
		} else if wire.Message != "" {
			refusal.Message = wire.Message
		}
	}
	return refusal
}

func externalInvocationPath(id, suffix string) (string, error) {
	if err := validateInvocationID(id); err != nil {
		return "", err
	}
	return "/invocations/" + url.PathEscape(id) + suffix, nil
}

func (c *externalClient) Open(ctx context.Context, draft *gollmv1.CreateInvocationRequest, key string) (string, error) {
	if err := validateOpen(draft); err != nil {
		return "", err
	}
	invocation := &gollmv1.Invocation{}
	if err := c.report(ctx, http.MethodPost, "/invocations", draft, invocation, key); err != nil {
		return "", err
	}
	if invocation.GetId() != draft.GetId() {
		return "", errors.New("tokengateway: open returned a different invocation id")
	}
	return invocation.GetId(), nil
}

func (c *externalClient) ReportUsage(ctx context.Context, invocationID string, draft *gollmv1.UsageEventDraft, key string) (*gollmv1.ReportUsageEventResponse, error) {
	if err := validateUsage(draft); err != nil {
		return nil, err
	}
	path, err := externalInvocationPath(invocationID, "/usage-events")
	if err != nil {
		return nil, err
	}
	response := &gollmv1.ReportUsageEventResponse{}
	request := &gollmv1.ReportUsageEventRequest{InvocationId: invocationID, Event: draft}
	if err := c.report(ctx, http.MethodPost, path, request, response, key); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *externalClient) ReportCost(ctx context.Context, invocationID string, draft *gollmv1.CostEventDraft, key string) (*gollmv1.ReportCostEventResponse, error) {
	if err := validateCost(draft, false); err != nil {
		return nil, err
	}
	path, err := externalInvocationPath(invocationID, "/cost-events")
	if err != nil {
		return nil, err
	}
	response := &gollmv1.ReportCostEventResponse{}
	request := &gollmv1.ReportCostEventRequest{InvocationId: invocationID, Event: draft}
	if err := c.report(ctx, http.MethodPost, path, request, response, key); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *externalClient) ReportLate(ctx context.Context, request *gollmv1.ReportLateEventRequest, key string) (*gollmv1.ReportLateEventResponse, error) {
	if err := validateLate(request); err != nil {
		return nil, err
	}
	path, err := externalInvocationPath(request.GetInvocationId(), "/late-events")
	if err != nil {
		return nil, err
	}
	response := &gollmv1.ReportLateEventResponse{}
	if err := c.report(ctx, http.MethodPost, path, request, response, key); err != nil {
		return nil, err
	}
	if !validLateState(response.GetCounterState()) {
		return nil, errors.New("tokengateway: late report returned an unknown counter state")
	}
	return response, nil
}

func (c *externalClient) Batch(ctx context.Context, request *gollmv1.BatchReportEventsRequest, key string) (*gollmv1.BatchReportEventsResponse, error) {
	if err := validateBatch(request); err != nil {
		return nil, err
	}
	response := &gollmv1.BatchReportEventsResponse{}
	if err := c.report(ctx, http.MethodPost, "/events:batch", request, response, key); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *externalClient) Correct(ctx context.Context, request *gollmv1.CorrectCostEventRequest, key string) (*gollmv1.CorrectCostEventResponse, error) {
	if err := validateCorrection(request); err != nil {
		return nil, err
	}
	path, err := externalInvocationPath(request.GetInvocationId(), "/corrections")
	if err != nil {
		return nil, err
	}
	response := &gollmv1.CorrectCostEventResponse{}
	if err := c.report(ctx, http.MethodPost, path, request, response, key); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *externalClient) Reconcile(ctx context.Context, request *gollmv1.ReconcileInvocationRequest, key string) (*gollmv1.ReconcileInvocationResponse, error) {
	if err := validateReconcile(request); err != nil {
		return nil, err
	}
	path := "/invocations/" + url.PathEscape(request.GetItemId()) + ":reconcile"
	body, err := json.Marshal(struct {
		Note string `json:"note,omitempty"`
	}{Note: request.GetNote()})
	if err != nil {
		return nil, errors.New("tokengateway: encode reconciliation")
	}
	response := &gollmv1.ReconcileInvocationResponse{}
	if err := c.reportBytes(ctx, path, body, response, key); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *externalClient) reportBytes(ctx context.Context, path string, body []byte, output proto.Message, key string) error {
	if err := validateWriteKey(key); err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, path, body, key)
	if err != nil {
		return err
	}
	responseBody, err := readExternalBody(resp)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return externalReportRefusal(resp.StatusCode, responseBody)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(responseBody, output); err != nil {
		return errors.New("tokengateway: invalid reconciliation reply")
	}
	return nil
}

func (c *externalClient) Get(ctx context.Context, invocationID string) (*gollmv1.GetInvocationResponse, error) {
	path, err := externalInvocationPath(invocationID, "")
	if err != nil {
		return nil, err
	}
	response := &gollmv1.GetInvocationResponse{}
	if err := c.report(ctx, http.MethodGet, path, nil, response, ""); err != nil {
		return nil, err
	}
	return response, nil
}
