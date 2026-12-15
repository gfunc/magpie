package tokengateway

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/protobuf/proto"
)

// Reporter is the typed usage and cost reporting boundary. The managed and
// external adapters share the pinned gollm messages and validate every draft
// before proof acquisition or network I/O.
type Reporter interface {
	Open(context.Context, *gollmv1.CreateInvocationRequest, string) (string, error)
	ReportUsage(context.Context, string, *gollmv1.UsageEventDraft, string) (*gollmv1.ReportUsageEventResponse, error)
	ReportCost(context.Context, string, *gollmv1.CostEventDraft, string) (*gollmv1.ReportCostEventResponse, error)
	ReportLate(context.Context, *gollmv1.ReportLateEventRequest, string) (*gollmv1.ReportLateEventResponse, error)
	Batch(context.Context, *gollmv1.BatchReportEventsRequest, string) (*gollmv1.BatchReportEventsResponse, error)
	Correct(context.Context, *gollmv1.CorrectCostEventRequest, string) (*gollmv1.CorrectCostEventResponse, error)
	Reconcile(context.Context, *gollmv1.ReconcileInvocationRequest, string) (*gollmv1.ReconcileInvocationResponse, error)
	Get(context.Context, string) (*gollmv1.GetInvocationResponse, error)
}

func validateInvocationID(id string) error {
	if !validOpaqueID(id, 126) {
		return errors.New("tokengateway: invalid invocation id")
	}
	return nil
}

func validOpaqueID(id string, max int) bool {
	if id == "" || len(id) > max || !asciiAlphanumeric(id[0]) {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		if !asciiAlphanumeric(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func asciiAlphanumeric(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func validReference(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func validateWriteKey(key string) error {
	if !ValidKey(key) {
		return errors.New("tokengateway: invalid idempotency key")
	}
	return nil
}

func validateOpen(draft *gollmv1.CreateInvocationRequest) error {
	if draft == nil {
		return errors.New("tokengateway: invocation draft is required")
	}
	if err := validateInvocationID(draft.GetId()); err != nil {
		return err
	}
	if err := validateRateCards(draft.GetProviderRateCardId(), draft.GetTenantRateCardId()); err != nil {
		return err
	}
	a := draft.GetAttribution()
	if a == nil {
		return nil
	}
	if a.GetTenant() != "" || a.GetPrincipal() != "" || a.GetCredentialId() != "" || a.GetWorkspaceId() != "" ||
		a.GetRunId() != "" || a.GetInitiator() != "" || a.GetTaskId() != "" || a.GetExternalActorId() != "" || a.GetModelSetId() != "" {
		return errors.New("tokengateway: caller identity is not reporting attribution")
	}
	for _, value := range []string{a.GetChannelId(), a.GetDeploymentId(), a.GetRequestedModel(), a.GetUpstreamModel(), a.GetServedModel()} {
		if value != "" && !validReference(value, 256) {
			return errors.New("tokengateway: invalid model attribution")
		}
	}
	return nil
}

func validateRateCards(provider, tenant string) error {
	for _, id := range []string{provider, tenant} {
		if id != "" && !validReference(id, 126) {
			return errors.New("tokengateway: invalid rate card id")
		}
	}
	return nil
}

func validateUsage(draft *gollmv1.UsageEventDraft) error {
	if draft == nil {
		return errors.New("tokengateway: usage draft is required")
	}
	if draft.GetChannelKeyId() != "" {
		return errors.New("tokengateway: local key names are not reporting data")
	}
	if draft.GetKind() == gollmv1.UsageKind_USAGE_KIND_UNSPECIFIED || draft.GetOutcome() == gollmv1.RequestOutcome_REQUEST_OUTCOME_UNSPECIFIED ||
		draft.GetOutcome() == gollmv1.RequestOutcome_REQUEST_OUTCOME_PENDING {
		return errors.New("tokengateway: usage kind and terminal outcome are required")
	}
	provenance := draft.GetProvenance()
	if draft.GetKind() == gollmv1.UsageKind_USAGE_KIND_INTERNAL {
		if provenance != gollmv1.UsageProvenance_USAGE_PROVENANCE_INTERNAL {
			return errors.New("tokengateway: internal usage needs internal provenance")
		}
	} else if provenance != gollmv1.UsageProvenance_USAGE_PROVENANCE_PROVIDER_ACTUAL && provenance != gollmv1.UsageProvenance_USAGE_PROVENANCE_RECEIPT_ACTUAL {
		return errors.New("tokengateway: measured usage provenance is required")
	}
	if draft.GetOccurredAt() == nil || !draft.GetOccurredAt().IsValid() {
		return errors.New("tokengateway: usage occurred_at is required")
	}
	if len(draft.GetQuantities()) == 0 {
		return errors.New("tokengateway: measured usage quantities are required")
	}
	for _, quantity := range draft.GetQuantities() {
		if quantity == nil || !validReference(quantity.GetKind(), 64) || !validReference(quantity.GetUnit(), 32) || !validDecimal(quantity.GetValue(), false) {
			return errors.New("tokengateway: invalid measured quantity")
		}
	}
	for _, value := range []string{draft.GetClientRef(), draft.GetParentEventId(), draft.GetUpstreamReceiptId(), draft.GetChannelId(), draft.GetDeploymentId(), draft.GetProtocolAdapterId()} {
		if value != "" && !validReference(value, 255) {
			return errors.New("tokengateway: invalid usage reference")
		}
	}
	return nil
}

func validateCost(draft *gollmv1.CostEventDraft, replacement bool) error {
	if draft == nil {
		return errors.New("tokengateway: cost draft is required")
	}
	if draft.GetChannelKeyId() != "" || draft.GetChannelKeyNameSnapshot() != "" || draft.GetChannelKeyFingerprintSnapshot() != "" {
		return errors.New("tokengateway: local key names and fingerprints are not cost data")
	}
	if !replacement && draft.GetKind() != gollmv1.CostKind_COST_KIND_ACTUAL {
		return errors.New("tokengateway: only actual cost is accepted")
	}
	if draft.GetUsageEventId() == "" {
		return errors.New("tokengateway: committed usage_event_id is required")
	}
	if err := validateMoney(draft.GetProviderCost()); err != nil {
		return err
	}
	if err := validateMoney(draft.GetTenantCharge()); err != nil {
		return err
	}
	if !replacement && decimalZero(draft.GetProviderCost().GetReportingAmount()) && decimalZero(draft.GetTenantCharge().GetReportingAmount()) {
		return errors.New("tokengateway: actual cost needs a nonzero money track")
	}
	if err := validateRateCards(draft.GetProviderRateCardId(), draft.GetTenantRateCardId()); err != nil {
		return err
	}
	if m := draft.GetChannelMultiplier(); m != "" && (!validDecimal(m, false) || strings.HasPrefix(m, "-") && !decimalZero(m)) {
		return errors.New("tokengateway: channel_multiplier must be an exact non-negative decimal")
	}
	if draft.GetProvenance() != gollmv1.CostProvenance_COST_PROVENANCE_PROVIDER_ACTUAL && draft.GetProvenance() != gollmv1.CostProvenance_COST_PROVENANCE_RECEIPT_ACTUAL {
		return errors.New("tokengateway: actual receipt provenance is required")
	}
	if draft.GetClientRef() != "" && !validReference(draft.GetClientRef(), 255) {
		return errors.New("tokengateway: invalid cost client_ref")
	}
	return nil
}

func validateMoney(money *gollmv1.Money) error {
	if money == nil {
		return errors.New("tokengateway: both exact money tracks are required")
	}
	if !validDecimal(money.GetOriginalAmount(), false) || !validDecimal(money.GetReportingAmount(), false) ||
		!validDecimal(money.GetFxRate(), true) {
		return errors.New("tokengateway: money and FX must be exact decimals")
	}
	if !validCurrency(money.GetOriginalCurrency()) || !validCurrency(money.GetReportingCurrency()) {
		return errors.New("tokengateway: money currencies are required")
	}
	if !validReference(money.GetFxSource(), 128) || money.GetFxAt() == nil || !money.GetFxAt().IsValid() {
		return errors.New("tokengateway: FX source and time are required")
	}
	return nil
}

func validCurrency(currency string) bool {
	if len(currency) != 3 {
		return false
	}
	for i := 0; i < len(currency); i++ {
		if currency[i] < 'A' || currency[i] > 'Z' {
			return false
		}
	}
	return true
}

func validDecimal(value string, positive bool) bool {
	if value == "" {
		return false
	}
	i := 0
	if value[0] == '-' {
		if positive {
			return false
		}
		i++
	} else if value[0] == '+' {
		return false
	}
	if i == len(value) {
		return false
	}
	digits, dot := 0, false
	for ; i < len(value); i++ {
		c := value[i]
		if c == '.' {
			if dot {
				return false
			}
			dot = true
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		digits++
	}
	if digits == 0 || strings.HasPrefix(value, "-.") || strings.HasPrefix(value, ".") || strings.HasSuffix(value, ".") {
		return false
	}
	return !positive || !decimalZero(value)
}

func decimalZero(value string) bool {
	return strings.Trim(value, "-0.") == ""
}

func validateLate(request *gollmv1.ReportLateEventRequest) error {
	if request == nil {
		return errors.New("tokengateway: late report is required")
	}
	if err := validateInvocationID(request.GetInvocationId()); err != nil {
		return err
	}
	if request.GetBudgetPoolId() != "" && !validReference(request.GetBudgetPoolId(), 126) {
		return errors.New("tokengateway: invalid budget pool id")
	}
	if err := validateCost(request.GetEvent(), false); err != nil {
		return err
	}
	if !validDecimal(request.GetEvent().GetProviderCost().GetReportingAmount(), true) {
		return errors.New("tokengateway: late actual provider cost must be positive")
	}
	return nil
}

func validateBatch(request *gollmv1.BatchReportEventsRequest) error {
	if request == nil {
		return errors.New("tokengateway: batch is required")
	}
	if err := validateInvocationID(request.GetInvocationId()); err != nil {
		return err
	}
	if len(request.GetUsage()) == 0 && len(request.GetCosts()) == 0 {
		return errors.New("tokengateway: batch must contain an event")
	}
	for _, usage := range request.GetUsage() {
		if err := validateUsage(usage); err != nil {
			return err
		}
	}
	for _, cost := range request.GetCosts() {
		if err := validateCost(cost, false); err != nil {
			return err
		}
	}
	return nil
}

func normalizeCorrection(request *gollmv1.CorrectCostEventRequest) (*gollmv1.CorrectCostEventRequest, error) {
	if request == nil {
		return nil, errors.New("tokengateway: correction is required")
	}
	if err := validateInvocationID(request.GetInvocationId()); err != nil {
		return nil, err
	}
	if request.GetOriginalEventId() == "" {
		return nil, errors.New("tokengateway: original_event_id is required")
	}
	replacement := request.GetReplacement()
	if replacement == nil {
		return nil, errors.New("tokengateway: correction replacement is required")
	}
	id := replacement.GetInvocationId()
	if id != "" && id != request.GetInvocationId() {
		return nil, errors.New("tokengateway: replacement invocation_id must match the correction invocation_id")
	}
	if replacement.GetId() != "" || replacement.GetReporterPrincipal() != "" || replacement.GetIdempotencyKey() != "" ||
		replacement.GetCreateTime() != nil || replacement.GetReversesEventId() != "" || replacement.GetCorrectionId() != "" ||
		replacement.GetUsageEventId() != "" || replacement.GetKind() != gollmv1.CostKind_COST_KIND_UNSPECIFIED {
		return nil, errors.New("tokengateway: correction replacement carries server-owned fields")
	}
	draft := &gollmv1.CostEventDraft{
		UsageEventId:                  "replacement",
		Kind:                          gollmv1.CostKind_COST_KIND_ACTUAL,
		ProviderCost:                  replacement.GetProviderCost(),
		TenantCharge:                  replacement.GetTenantCharge(),
		ProviderRateCardId:            replacement.GetProviderRateCardId(),
		TenantRateCardId:              replacement.GetTenantRateCardId(),
		ChannelKeyId:                  replacement.GetChannelKeyId(),
		ChannelKeyNameSnapshot:        replacement.GetChannelKeyNameSnapshot(),
		ChannelKeyFingerprintSnapshot: replacement.GetChannelKeyFingerprintSnapshot(),
		ChannelMultiplier:             replacement.GetChannelMultiplier(),
		Components:                    replacement.GetComponents(),
		Provenance:                    replacement.GetProvenance(),
	}
	if err := validateCost(draft, true); err != nil {
		return nil, err
	}
	if id != request.GetInvocationId() {
		request = proto.CloneOf(request)
		request.Replacement.InvocationId = request.GetInvocationId()
	}
	return request, nil
}

func validateReconcile(request *gollmv1.ReconcileInvocationRequest) error {
	if request == nil || !validOpaqueID(request.GetItemId(), 137) {
		return errors.New("tokengateway: invalid reconciliation item id")
	}
	if len(request.GetNote()) > 2048 || !utf8.ValidString(request.GetNote()) {
		return errors.New("tokengateway: invalid reconciliation note")
	}
	return nil
}
