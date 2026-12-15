package tokengateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type observationJSON struct {
	Kind         string      `json:"kind"`
	OperationID  string      `json:"operation_id"`
	InvocationID string      `json:"invocation_id"`
	Usage        *usageJSON  `json:"usage,omitempty"`
	Actual       *actualJSON `json:"actual,omitempty"`
}

type usageJSON struct {
	OccurredAt string         `json:"occurred_at"`
	Outcome    string         `json:"outcome"`
	Quantities []quantityJSON `json:"quantities"`
	ReceiptID  string         `json:"receipt_id"`
	UsageKind  string         `json:"usage_kind"`
	Provenance string         `json:"provenance"`
}

type quantityJSON struct {
	Kind  string `json:"kind"`
	Unit  string `json:"unit"`
	Value string `json:"value"`
}

type actualJSON struct {
	UsageEventID       string    `json:"usage_event_id"`
	ProviderCost       moneyJSON `json:"provider_cost"`
	TenantCharge       moneyJSON `json:"tenant_charge"`
	ProviderRateCardID string    `json:"provider_rate_card_id"`
	TenantRateCardID   string    `json:"tenant_rate_card_id"`
	ChannelMultiplier  string    `json:"channel_multiplier"`
	Provenance         string    `json:"provenance"`
	BudgetPoolID       string    `json:"budget_pool_id,omitempty"`
}

type moneyJSON struct {
	OriginalAmount    string `json:"original_amount"`
	OriginalCurrency  string `json:"original_currency"`
	ReportingAmount   string `json:"reporting_amount"`
	ReportingCurrency string `json:"reporting_currency"`
	FxRate            string `json:"fx_rate"`
	FxSource          string `json:"fx_source"`
	FxAt              string `json:"fx_at"`
}

// DecodeObservation parses one strict observation. It never forwards the input
// JSON. Unknown, duplicate, secret, identity, and server-owned members fail at
// this boundary before a client is constructed.
func DecodeObservation(reader io.Reader) (Observation, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, (1<<20)+1))
	if err != nil {
		return Observation{}, errors.New("tokengateway: read observation")
	}
	if len(raw) == 0 || len(raw) > 1<<20 {
		return Observation{}, errors.New("tokengateway: observation must be one JSON object of at most 1 MiB")
	}
	if err := rejectDuplicateMembers(raw); err != nil {
		return Observation{}, err
	}
	var wire observationJSON
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return Observation{}, fmt.Errorf("tokengateway: invalid observation: %w", err)
	}
	if err := requireJSONEOF(dec); err != nil {
		return Observation{}, err
	}
	observation := Observation{Kind: ObservationKind(wire.Kind), OperationID: wire.OperationID, InvocationID: wire.InvocationID}
	if !validOperationCorrelation(observation.OperationID, observation.InvocationID) {
		return Observation{}, errors.New("tokengateway: operation_id and invocation_id must preserve the original correlation")
	}
	if wire.Usage != nil {
		usage, err := wire.Usage.proto()
		if err != nil {
			return Observation{}, err
		}
		observation.Usage = usage
	}
	if wire.Actual != nil {
		actual, err := wire.Actual.proto()
		if err != nil {
			return Observation{}, err
		}
		observation.Actual = &actual
	}
	if err := validateObservation(observation); err != nil {
		return Observation{}, err
	}
	return observation, nil
}

func (u usageJSON) proto() (*gollmv1.UsageEventDraft, error) {
	kind, ok := gollmv1.UsageKind_value[u.UsageKind]
	if !ok {
		return nil, errors.New("tokengateway: unknown usage_kind")
	}
	outcome, ok := gollmv1.RequestOutcome_value[u.Outcome]
	if !ok {
		return nil, errors.New("tokengateway: unknown usage outcome")
	}
	provenance, ok := gollmv1.UsageProvenance_value[u.Provenance]
	if !ok {
		return nil, errors.New("tokengateway: unknown usage provenance")
	}
	occurredAt, err := parseReportTime(u.OccurredAt)
	if err != nil {
		return nil, errors.New("tokengateway: invalid occurred_at")
	}
	draft := &gollmv1.UsageEventDraft{UpstreamReceiptId: u.ReceiptID, Kind: gollmv1.UsageKind(kind), Outcome: gollmv1.RequestOutcome(outcome), Provenance: gollmv1.UsageProvenance(provenance), OccurredAt: occurredAt}
	for _, quantity := range u.Quantities {
		draft.Quantities = append(draft.Quantities, &gollmv1.Quantity{Kind: quantity.Kind, Unit: quantity.Unit, Value: quantity.Value})
	}
	return draft, nil
}

func (a actualJSON) proto() (ActualReceipt, error) {
	providerCost, err := a.ProviderCost.proto()
	if err != nil {
		return ActualReceipt{}, err
	}
	tenantCharge, err := a.TenantCharge.proto()
	if err != nil {
		return ActualReceipt{}, err
	}
	provenance, ok := gollmv1.CostProvenance_value[a.Provenance]
	if !ok {
		return ActualReceipt{}, errors.New("tokengateway: unknown cost provenance")
	}
	receipt := ActualReceipt{UsageEventID: a.UsageEventID, BudgetPoolID: a.BudgetPoolID, Cost: &gollmv1.CostEventDraft{
		UsageEventId: a.UsageEventID, Kind: gollmv1.CostKind_COST_KIND_ACTUAL, ProviderCost: providerCost, TenantCharge: tenantCharge,
		ProviderRateCardId: a.ProviderRateCardID, TenantRateCardId: a.TenantRateCardID, ChannelMultiplier: a.ChannelMultiplier, Provenance: gollmv1.CostProvenance(provenance),
	}}
	return receipt, nil
}

func (m moneyJSON) proto() (*gollmv1.Money, error) {
	fxAt, err := parseReportTime(m.FxAt)
	if err != nil {
		return nil, errors.New("tokengateway: invalid fx_at")
	}
	return &gollmv1.Money{OriginalAmount: m.OriginalAmount, OriginalCurrency: m.OriginalCurrency, ReportingAmount: m.ReportingAmount, ReportingCurrency: m.ReportingCurrency, FxRate: m.FxRate, FxSource: m.FxSource, FxAt: fxAt}, nil
}

func parseReportTime(value string) (*timestamppb.Timestamp, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, err
	}
	return timestamppb.New(parsed), nil
}

func rejectDuplicateMembers(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := walkJSONValue(dec); err != nil {
		return fmt.Errorf("tokengateway: invalid observation: %w", err)
	}
	return requireJSONEOF(dec)
}

func walkJSONValue(dec *json.Decoder) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("object member name is not a string")
			}
			if seen[key] {
				return fmt.Errorf("duplicate member %q", key)
			}
			seen[key] = true
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	default:
		return errors.New("unexpected JSON delimiter")
	}
}

func requireJSONEOF(dec *json.Decoder) error {
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("tokengateway: trailing JSON data")
		}
		return fmt.Errorf("tokengateway: trailing JSON data: %w", err)
	}
	return nil
}
