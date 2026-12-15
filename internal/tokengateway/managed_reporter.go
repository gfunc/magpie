package tokengateway

import (
	"context"
	"errors"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

const (
	costGetInvocationFullMethod       = "/gollm.v1.CostService/GetInvocation"
	costCorrectEventFullMethod        = "/gollm.v1.CostService/CorrectCostEvent"
	costReconcileInvocationFullMethod = "/gollm.v1.CostService/ReconcileInvocation"
)

func (c *managedClient) withWrite(ctx context.Context, key string) (context.Context, error) {
	if err := validateWriteKey(key); err != nil {
		return nil, err
	}
	ctx, err := c.withBearer(ctx)
	if err != nil {
		return nil, err
	}
	return metadata.AppendToOutgoingContext(ctx, "idempotency-key", key), nil
}

func (c *managedClient) Open(ctx context.Context, draft *gollmv1.CreateInvocationRequest, key string) (string, error) {
	if err := validateOpen(draft); err != nil {
		return "", err
	}
	ctx, err := c.withWrite(ctx, key)
	if err != nil {
		return "", err
	}
	invocation, err := c.reporter.CreateInvocation(ctx, draft)
	if err != nil {
		return "", refusalFromError(err)
	}
	if invocation.GetId() != draft.GetId() {
		return "", errors.New("tokengateway: open returned a different invocation id")
	}
	return invocation.GetId(), nil
}

func (c *managedClient) ReportUsage(ctx context.Context, invocationID string, draft *gollmv1.UsageEventDraft, key string) (*gollmv1.ReportUsageEventResponse, error) {
	if err := validateInvocationID(invocationID); err != nil {
		return nil, err
	}
	if err := validateUsage(draft); err != nil {
		return nil, err
	}
	ctx, err := c.withWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	response, err := c.reporter.ReportUsageEvent(ctx, &gollmv1.ReportUsageEventRequest{InvocationId: invocationID, Event: draft})
	if err != nil {
		return nil, refusalFromError(err)
	}
	return response, nil
}

func (c *managedClient) ReportCost(ctx context.Context, invocationID string, draft *gollmv1.CostEventDraft, key string) (*gollmv1.ReportCostEventResponse, error) {
	if err := validateInvocationID(invocationID); err != nil {
		return nil, err
	}
	if err := validateCost(draft, false); err != nil {
		return nil, err
	}
	ctx, err := c.withWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	response, err := c.reporter.ReportCostEvent(ctx, &gollmv1.ReportCostEventRequest{InvocationId: invocationID, Event: draft})
	if err != nil {
		return nil, refusalFromError(err)
	}
	return response, nil
}

func (c *managedClient) ReportLate(ctx context.Context, request *gollmv1.ReportLateEventRequest, key string) (*gollmv1.ReportLateEventResponse, error) {
	if err := validateLate(request); err != nil {
		return nil, err
	}
	ctx, err := c.withWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	response, err := c.reporter.ReportLateEvent(ctx, request)
	if err != nil {
		return nil, refusalFromError(err)
	}
	if !validLateState(response.GetCounterState()) {
		return nil, errors.New("tokengateway: late report returned an unknown counter state")
	}
	return response, nil
}

func validLateState(state string) bool {
	return state == "applied" || state == "pending" || state == "ledger_only"
}

func (c *managedClient) Batch(ctx context.Context, request *gollmv1.BatchReportEventsRequest, key string) (*gollmv1.BatchReportEventsResponse, error) {
	if err := validateBatch(request); err != nil {
		return nil, err
	}
	ctx, err := c.withWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	response, err := c.reporter.BatchReportEvents(ctx, request)
	if err != nil {
		return nil, refusalFromError(err)
	}
	return response, nil
}

func (c *managedClient) Correct(ctx context.Context, request *gollmv1.CorrectCostEventRequest, key string) (*gollmv1.CorrectCostEventResponse, error) {
	normalized, err := normalizeCorrection(request)
	if err != nil {
		return nil, err
	}
	ctx, err = c.withWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	wire := proto.CloneOf(normalized)
	// gollm derives this ID but includes it in the request fingerprint.
	wire.Replacement.InvocationId = ""
	response := &gollmv1.CorrectCostEventResponse{}
	if err := c.conn.Invoke(ctx, costCorrectEventFullMethod, wire, response); err != nil {
		return nil, refusalFromError(err)
	}
	return response, nil
}

func (c *managedClient) Reconcile(ctx context.Context, request *gollmv1.ReconcileInvocationRequest, key string) (*gollmv1.ReconcileInvocationResponse, error) {
	if err := validateReconcile(request); err != nil {
		return nil, err
	}
	ctx, err := c.withWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	response := &gollmv1.ReconcileInvocationResponse{}
	if err := c.conn.Invoke(ctx, costReconcileInvocationFullMethod, request, response); err != nil {
		return nil, refusalFromError(err)
	}
	return response, nil
}

func (c *managedClient) Get(ctx context.Context, invocationID string) (*gollmv1.GetInvocationResponse, error) {
	if err := validateInvocationID(invocationID); err != nil {
		return nil, err
	}
	ctx, err := c.withBearer(ctx)
	if err != nil {
		return nil, err
	}
	response := &gollmv1.GetInvocationResponse{}
	if err := c.conn.Invoke(ctx, costGetInvocationFullMethod, &gollmv1.GetInvocationRequest{InvocationId: invocationID}, response); err != nil {
		return nil, refusalFromError(err)
	}
	return response, nil
}
