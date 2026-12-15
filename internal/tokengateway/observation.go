package tokengateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/proto"
)

// ObservationKind is one accepted local observation variant.
type ObservationKind string

const (
	UsageOnly       ObservationKind = "usage_only"
	ImmediateActual ObservationKind = "immediate_actual"
	LateActual      ObservationKind = "late_actual"
)

// Observation carries one original Magpie operation. It has no provider
// object, raw request or response, header, secret, or asserted caller identity.
type Observation struct {
	Kind         ObservationKind
	OperationID  string
	InvocationID string
	Usage        *gollmv1.UsageEventDraft
	Actual       *ActualReceipt
}

// ActualReceipt is the trusted producer's exact actual cost. BudgetPoolID is
// used only for LateActual. Cost always names the committed UsageEvent.
type ActualReceipt struct {
	UsageEventID string
	Cost         *gollmv1.CostEventDraft
	BudgetPoolID string
}

// ReportAck returns stored correlation and the committed late state.
type ReportAck struct {
	OperationID  string `json:"operation_id"`
	InvocationID string `json:"invocation_id"`
	UsageID      string `json:"usage_id,omitempty"`
	CostID       string `json:"cost_id,omitempty"`
	Duplicate    bool   `json:"duplicate"`
	CounterState string `json:"counter_state,omitempty"`
}

// Observer opens and reports opted-in local operations through one Reporter.
type Observer struct {
	Reporter Reporter
}

// Operation is one logical local call and its stable write correlation.
type Operation struct {
	OperationID  string
	InvocationID string
	reporter     Reporter
	openKey      string
	usageKey     string
	actualKey    string
}

// Open allocates one random operation and opens its stable Invocation before
// the caller starts any provider operation.
func (o Observer) Open(ctx context.Context, draft *gollmv1.CreateInvocationRequest) (Operation, error) {
	if o.Reporter == nil {
		return Operation{}, errors.New("tokengateway: reporter is not configured")
	}
	if draft == nil {
		return Operation{}, errors.New("tokengateway: invocation draft is required")
	}
	operationID, err := newOperationID()
	if err != nil {
		return Operation{}, err
	}
	operation := operationForID(o.Reporter, operationID)
	draft = proto.Clone(draft).(*gollmv1.CreateInvocationRequest)
	draft.Id = operation.InvocationID
	if err := validateOpen(draft); err != nil {
		return Operation{}, err
	}
	id, err := o.Reporter.Open(ctx, draft, operation.openKey)
	if err != nil {
		return Operation{}, err
	}
	if id != operation.InvocationID {
		return Operation{}, errors.New("tokengateway: open returned a different invocation id")
	}
	operation.InvocationID = id
	return operation, nil
}

func newOperationID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("tokengateway: allocate operation id")
	}
	return hex.EncodeToString(raw[:]), nil
}

func operationForID(reporter Reporter, operationID string) Operation {
	return Operation{
		OperationID:  operationID,
		InvocationID: "inv_magpie_" + operationID,
		reporter:     reporter,
		openKey:      "mgp_open_" + operationID,
		usageKey:     "mgp_usage_" + operationID,
		actualKey:    "mgp_actual_" + operationID,
	}
}

func validOperationCorrelation(operationID, invocationID string) bool {
	if len(operationID) != 32 || invocationID != "inv_magpie_"+operationID {
		return false
	}
	for i := 0; i < len(operationID); i++ {
		if operationID[i] < '0' || operationID[i] > '9' && (operationID[i] < 'a' || operationID[i] > 'f') {
			return false
		}
	}
	return true
}

func validateObservation(observation Observation) error {
	switch observation.Kind {
	case UsageOnly:
		if observation.Usage == nil || observation.Actual != nil {
			return errors.New("tokengateway: usage_only requires usage and no actual")
		}
		return validateUsage(observation.Usage)
	case ImmediateActual, LateActual:
		if observation.Actual == nil || observation.Usage != nil {
			return errors.New("tokengateway: actual observation requires only an actual receipt")
		}
		receipt := observation.Actual
		if receipt.UsageEventID == "" || receipt.Cost == nil || receipt.Cost.GetUsageEventId() != receipt.UsageEventID {
			return errors.New("tokengateway: actual receipt must name its committed UsageEvent")
		}
		if observation.Kind == LateActual {
			return validateLate(&gollmv1.ReportLateEventRequest{InvocationId: observation.InvocationID, BudgetPoolId: receipt.BudgetPoolID, Event: receipt.Cost})
		}
		if receipt.BudgetPoolID != "" {
			return errors.New("tokengateway: budget_pool_id is only for late actuals")
		}
		return validateCost(receipt.Cost, false)
	default:
		return errors.New("tokengateway: unknown observation kind")
	}
}

// ReportObservation replays the original observation without opening another
// Invocation or executing a provider operation.
func (o Observer) ReportObservation(ctx context.Context, observation Observation) (ReportAck, error) {
	if o.Reporter == nil {
		return ReportAck{}, errors.New("tokengateway: reporter is not configured")
	}
	if !validOperationCorrelation(observation.OperationID, observation.InvocationID) {
		return ReportAck{}, errors.New("tokengateway: original operation and invocation are required")
	}
	if err := validateObservation(observation); err != nil {
		return ReportAck{}, err
	}
	operation := operationForID(o.Reporter, observation.OperationID)
	switch observation.Kind {
	case UsageOnly:
		if observation.Usage == nil || observation.Actual != nil {
			return ReportAck{}, errors.New("tokengateway: usage_only requires usage and no actual")
		}
		return operation.ReportUsage(ctx, observation.Usage)
	case ImmediateActual, LateActual:
		if observation.Actual == nil || observation.Usage != nil {
			return ReportAck{}, errors.New("tokengateway: actual observation requires only an actual receipt")
		}
		return operation.ReportActual(ctx, observation.Kind, *observation.Actual)
	default:
		return ReportAck{}, errors.New("tokengateway: unknown observation kind")
	}
}

// ReportUsage commits measured usage with the operation's bounded usage key.
func (o Operation) ReportUsage(ctx context.Context, draft *gollmv1.UsageEventDraft) (ReportAck, error) {
	response, err := o.reporter.ReportUsage(ctx, o.InvocationID, draft, o.usageKey)
	if err != nil {
		return ReportAck{OperationID: o.OperationID, InvocationID: o.InvocationID}, err
	}
	return ReportAck{OperationID: o.OperationID, InvocationID: o.InvocationID, UsageID: response.GetEvent().GetId(), Duplicate: response.GetDuplicate()}, nil
}

// ReportActual commits an immediate or late actual with the same actual key.
func (o Operation) ReportActual(ctx context.Context, kind ObservationKind, receipt ActualReceipt) (ReportAck, error) {
	if receipt.UsageEventID == "" || receipt.Cost == nil || receipt.Cost.GetUsageEventId() != receipt.UsageEventID {
		return ReportAck{}, errors.New("tokengateway: actual receipt must name its committed UsageEvent")
	}
	ack := ReportAck{OperationID: o.OperationID, InvocationID: o.InvocationID, UsageID: receipt.UsageEventID}
	switch kind {
	case ImmediateActual:
		if receipt.BudgetPoolID != "" {
			return ack, errors.New("tokengateway: budget_pool_id is only for late actuals")
		}
		response, err := o.reporter.ReportCost(ctx, o.InvocationID, receipt.Cost, o.actualKey)
		if err != nil {
			return ack, err
		}
		ack.CostID, ack.Duplicate = response.GetEvent().GetId(), response.GetDuplicate()
		return ack, nil
	case LateActual:
		response, err := o.reporter.ReportLate(ctx, &gollmv1.ReportLateEventRequest{InvocationId: o.InvocationID, BudgetPoolId: receipt.BudgetPoolID, Event: receipt.Cost}, o.actualKey)
		if err != nil {
			return ack, err
		}
		ack.CostID, ack.Duplicate, ack.CounterState = response.GetEvent().GetId(), response.GetDuplicate(), response.GetCounterState()
		return ack, nil
	default:
		return ack, errors.New("tokengateway: actual receipt kind is immediate_actual or late_actual")
	}
}
