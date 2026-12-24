package processor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	"github.com/free5gc/chf/internal/abmf"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/chf/internal/rating"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
)

const (
	chargingUpdateOperation  = "update"
	chargingReleaseOperation = "release"
)

func chargingProblem(err error) *models.ProblemDetails {
	// TS 29.500 Table 5.2.7.2-1: an overloaded NF answers 503 NF_CONGESTION.
	if errors.Is(err, charging.ErrCapacity) || errors.Is(err, charging.ErrCongested) {
		return &models.ProblemDetails{
			Title: http.StatusText(http.StatusServiceUnavailable), Status: http.StatusServiceUnavailable,
			Cause: "NF_CONGESTION", Detail: err.Error(),
		}
	}
	// TS 32.291 5.2.2.3/5.2.2.4 step 2b: a 4xx/5xx carries a cause; the
	// TS 29.500 common errors apply (6.1.7.3). The invocation is still being
	// processed or the CHF is stopping: a temporary overload for the consumer.
	if errors.Is(err, charging.ErrPending) || errors.Is(err, charging.ErrStopped) {
		return &models.ProblemDetails{
			Title: http.StatusText(http.StatusServiceUnavailable), Status: http.StatusServiceUnavailable,
			Cause: "NF_CONGESTION", Detail: err.Error(),
		}
	}
	return openapi.ProblemDetailsSystemFailure(err.Error())
}

func invalidChargingSequence(err error) *models.ProblemDetails {
	return &models.ProblemDetails{
		Status: http.StatusBadRequest,
		Cause:  "MANDATORY_IE_INCORRECT",
		Detail: err.Error(),
		InvalidParams: []models.InvalidParam{
			{Param: "/invocationSequenceNumber", Reason: err.Error()},
		},
	}
}

// invalidChargingRequest reports the IE at pointer with the TS 29.500
// "invalidParams" that Table 5.2.7.2-1 NOTE 1 requires for these causes.
func invalidChargingRequest(cause, pointer, reason string) *models.ProblemDetails {
	return &models.ProblemDetails{
		Title: http.StatusText(http.StatusBadRequest), Status: http.StatusBadRequest,
		Cause: cause, Detail: reason,
		InvalidParams: []models.InvalidParam{{Param: pointer, Reason: reason}},
	}
}

// unknownChargingSubscriber is TS 32.291 Table 6.1.7.3-1 USER_UNKNOWN (404).
func unknownChargingSubscriber(supi string) *models.ProblemDetails {
	return &models.ProblemDetails{
		Title: http.StatusText(http.StatusNotFound), Status: http.StatusNotFound,
		Cause: "USER_UNKNOWN", Detail: fmt.Sprintf("subscriber %s not found", supi),
	}
}

func missingChargingSession(ref string) *models.ProblemDetails {
	return &models.ProblemDetails{
		Title: "Context Not Found", Status: http.StatusNotFound,
		Cause: "CONTEXT_NOT_FOUND", Detail: fmt.Sprintf("ChargingDataRef[%s] not found", ref),
	}
}

func (p *Processor) sendAccountDebit(ue *chf_context.ChfUe, request *charging_datatype.AccountDebitRequest) (
	*charging_datatype.AccountDebitResponse, error,
) {
	if p.accountDebit != nil {
		return p.accountDebit(ue, request)
	}
	return abmf.SendAccountDebitRequest(ue, request)
}

func (p *Processor) sendServiceUsage(ue *chf_context.ChfUe, request *charging_datatype.ServiceUsageRequest) (
	*charging_datatype.ServiceUsageResponse, error,
) {
	if p.serviceUsage != nil {
		return p.serviceUsage(ue, request)
	}
	return rating.SendServiceUsageRequest(ue, request)
}

func legacySMFInvocation(data models.Chf_ConvCharging_ChargingDataRequest) bool {
	return data.InvocationTimeStamp != nil && !data.InvocationTimeStamp.IsZero() &&
		data.NfConsumerIdentification != nil &&
		data.NfConsumerIdentification.NodeFunctionality == models.Chf_ConvCharging_NodeFunctionality_SMF
}

// beginChargingRequest only claims or looks up an invocation. Each API owns
// its typed response, session validation, accounting and CDR processing.
func (p *Processor) beginChargingRequest(
	data models.Chf_ConvCharging_ChargingDataRequest, ref, operation string, sequenceMissing bool,
) (*charging.Record, *models.ProblemDetails) {
	switch {
	case ref == "":
		return nil, invalidChargingRequest("MANDATORY_IE_INCORRECT", "chargingDataRef", "empty ChargingDataRef")
	case data.SubscriberIdentifier == "":
		return nil, invalidChargingRequest("MANDATORY_IE_MISSING", "/subscriberIdentifier",
			"subscriberIdentifier is missing")
	case data.InvocationSequenceNumber < 0:
		return nil, invalidChargingRequest("MANDATORY_IE_INCORRECT", "/invocationSequenceNumber",
			"invocationSequenceNumber must not be negative")
	}
	canonical := data
	canonical.RetransmissionIndicator = false
	fingerprint, err := charging.Digest(canonical)
	if err != nil {
		return nil, chargingProblem(err)
	}
	body, err := json.Marshal(canonical)
	if err != nil {
		return nil, chargingProblem(err)
	}
	identity := charging.Identity{
		Request: body, Session: ref, Sequence: data.InvocationSequenceNumber,
		Operation: operation, Fingerprint: fingerprint,
	}
	if sequenceMissing {
		if !legacySMFInvocation(data) {
			return nil, invalidChargingRequest("MANDATORY_IE_MISSING", "/invocationSequenceNumber",
				"missing charging invocation sequence")
		}
		identity.LegacyTime = data.InvocationTimeStamp.UTC()
		identity.ReplayOnly = data.RetransmissionIndicator
	}
	record, err := p.requests.Begin(identity)
	if err != nil {
		if errors.Is(err, charging.ErrConflict) || errors.Is(err, charging.ErrExpired) {
			return nil, invalidChargingSequence(err)
		}
		return nil, chargingProblem(err)
	}
	if record.State == charging.Rejected {
		var problem models.ProblemDetails
		if err = json.Unmarshal(record.Result.Body, &problem); err != nil {
			return nil, chargingProblem(err)
		}
		return nil, &problem
	}
	return record, nil
}

// A lookup rejection occurs before any accounting effect and can release the fence.
func (p *Processor) rejectChargingRequest(
	record *charging.Record, problem *models.ProblemDetails,
) *models.ProblemDetails {
	body, err := json.Marshal(problem)
	if err != nil {
		return chargingProblem(err)
	}
	p.requests.Finish(record, charging.Result{Status: int(problem.Status), Body: body}, charging.Rejected)
	return problem
}

// TS 32.291 6.1.7.3: missing rating or account data is CHARGING_FAILED.
func chargingFailed(err error) *models.ProblemDetails {
	return &models.ProblemDetails{
		Status: http.StatusBadRequest, Cause: "CHARGING_FAILED", Detail: err.Error(),
	}
}

// failChargingRequest ends a failed invocation. A first attempt in which every
// account request was answered and none applied has no accounting effect, so
// it must not hold the session's invocation fence: CHARGING_FAILED is final
// and congestion forgets the invocation so a retry starts again. Otherwise the
// outcome is uncertain and only the same invocation can resume it, so the
// answer is a 5xx that the consumer retries with the same sequence number.
func (p *Processor) failChargingRequest(record *charging.Record, err error) *models.ProblemDetails {
	// A retry can hold steps whose earlier account outcome is unknown.
	unapplied := !record.Retry && len(record.SettlementPlan.Outcomes) == 0
	switch {
	case unapplied && errors.Is(err, charging.ErrChargingDataNotFound):
		return p.rejectChargingRequest(record, chargingFailed(err))
	case unapplied && errors.Is(err, charging.ErrCongested):
		p.requests.Abort(record)
		return chargingProblem(err)
	}
	record.Failure = err.Error()
	p.requests.Fail(record, p.expireChargingRequest)
	if errors.Is(err, charging.ErrCongested) {
		return chargingProblem(err)
	}
	return chargingProblem(fmt.Errorf("charging operation awaiting the same invocation retry: %w", err))
}

func (p *Processor) captureServiceUsage(
	ue *chf_context.ChfUe, request *charging_datatype.ServiceUsageRequest, ratings *[]charging.RatingExchange,
) (*charging_datatype.ServiceUsageResponse, error) {
	response, err := p.sendServiceUsage(ue, request)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, fmt.Errorf("rating response is nil")
	}
	// The caller reuses SUR and tariff pointers. Freeze a deep copy immediately.
	body, err := charging.EncodeSnapshot(charging.RatingExchange{Request: *request, Response: *response})
	if err != nil {
		return nil, err
	}
	var exchange charging.RatingExchange
	if err = charging.DecodeSnapshot(body, &exchange); err != nil {
		return nil, err
	}
	*ratings = append(*ratings, exchange)
	return &exchange.Response, nil
}

func (p *Processor) saveSettlementStep(record *charging.Record, step *charging.SettlementStep) error {
	if record == nil {
		return nil
	}
	body, err := charging.EncodeSnapshot(step)
	if err != nil {
		return err
	}
	record.SettlementPlan.Steps[strconv.Itoa(step.UsageIndex)] = body
	return nil
}

func (p *Processor) saveSettlementOutcome(
	record *charging.Record, index int, outcome *charging.SettlementOutcome,
) error {
	if record == nil {
		return nil
	}
	body, err := charging.EncodeSnapshot(outcome)
	if err != nil {
		return err
	}
	record.SettlementPlan.Outcomes[strconv.Itoa(index)] = body
	return nil
}

// A legacy report without UPFID cannot identify one owner among named UPFs.
// Validate the whole request before any entry changes an account or quota.
func validateQuotaOwners(
	ue *chf_context.ChfUe, data models.Chf_ConvCharging_ChargingDataRequest, ref string,
) *models.ProblemDetails {
	owners := make(map[int32]bool)
	pointer := "/multipleUnitUsage"
	check := func(rg int32, named bool) *models.ProblemDetails {
		if previous, exists := owners[rg]; exists && previous != named {
			return invalidChargingRequest("MANDATORY_IE_INCORRECT", pointer,
				fmt.Sprintf("UPFID must be consistently present or absent for rating group %d", rg))
		}
		owners[rg] = named
		return nil
	}
	for key, state := range ue.Quotas {
		if key.ChargingDataRef == ref && !state.Closed {
			if problem := check(key.RatingGroup, key.UPFID != ""); problem != nil {
				return problem
			}
		}
	}
	for i, usage := range data.MultipleUnitUsage {
		pointer = fmt.Sprintf("/multipleUnitUsage/%d/uPFID", i)
		for _, units := range usage.UsedUnitContainer {
			if units.QuotaManagementIndicator == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING {
				if problem := check(usage.RatingGroup, usage.UPFID != ""); problem != nil {
					return problem
				}
				break
			}
		}
	}
	return nil
}

func (p *Processor) findChargingUE(supi string, record *charging.Record) (*chf_context.ChfUe, *models.ProblemDetails) {
	ue, ok := chf_context.GetSelf().ChfUeFindBySupi(supi)
	if !ok {
		return nil, p.rejectChargingRequest(record, unknownChargingSubscriber(supi))
	}
	return ue, nil
}

func (p *Processor) applyQuota(record *charging.Record, index int) (charging.QuotaState, error) {
	var outcome charging.SettlementOutcome
	err := charging.DecodeSnapshot(record.SettlementPlan.Outcomes[strconv.Itoa(index)], &outcome)
	return outcome.After, err
}

func (p *Processor) rechargeQuotas(ue *chf_context.ChfUe, rg int32) (bool, error) {
	if ue.PendingRecharges == nil {
		ue.PendingRecharges = make(map[charging.QuotaKey]bool)
	}
	for key, state := range ue.Quotas {
		if key.RatingGroup == rg && !state.Closed {
			ue.PendingRecharges[key] = true
		}
	}
	return ue.RechargeRatingGroup(rg), nil
}

// A recharge cannot change the result of an already-started invocation. Keep
// its notice in memory until a fresh invocation can use the recharged balance.
func applyPendingRecharges(ue *chf_context.ChfUe, record *charging.Record) {
	if len(record.SettlementPlan.Steps) != 0 {
		return
	}
	for key := range ue.PendingRecharges {
		if key.ChargingDataRef != record.Session {
			continue
		}
		state := ue.Quotas[key]
		if !state.Closed {
			state.Exhausted = false
			state.RatingType = charging_datatype.REQ_SUBTYPE_RESERVE
			ue.Quotas[key] = state
		}
		delete(ue.PendingRecharges, key)
	}
}

// The resource watermark outlives the bounded response cache. Eviction must
// never turn a previously applied invocation into another debit.
func (p *Processor) validateChargingSequence(ue *chf_context.ChfUe, record *charging.Record) *models.ProblemDetails {
	progress := ue.CDRProgress[record.Session]
	if record.Retry {
		return nil
	}
	if !record.LegacyTime.IsZero() {
		// Create must opt the resource into timestamp-based requests. Its watermark
		// survives response eviction, so even an old unmarked duplicate cannot debit twice.
		if progress.LegacyTime.IsZero() || !record.LegacyTime.After(progress.LegacyTime) {
			return p.rejectChargingRequest(record, invalidChargingSequence(charging.ErrExpired))
		}
		return nil
	}
	if progress.EventID != "" && (!progress.LegacyTime.IsZero() || record.Sequence <= progress.Sequence) {
		return p.rejectChargingRequest(record, invalidChargingSequence(charging.ErrExpired))
	}
	return nil
}

// Call with CULock held. The response replay cache owns no UE/CDR pointers.
func retireChargingResource(ue *chf_context.ChfUe, ref string) {
	delete(ue.Cdr, ref)
	delete(ue.CDRProgress, ref)
	delete(ue.NotifyURIs, ref)
	for key := range ue.Quotas {
		if key.ChargingDataRef == ref {
			delete(ue.Quotas, key)
		}
	}
	for key := range ue.PendingRecharges {
		if key.ChargingDataRef == ref {
			delete(ue.PendingRecharges, key)
		}
	}
	kept := ue.Records[:0]
	for _, current := range ue.Records {
		if string(current.ChargingFunctionRecord.ChargingSessionIdentifier.Value) != ref {
			kept = append(kept, current)
		}
	}
	clear(ue.Records[len(kept):])
	ue.Records = kept
	self := chf_context.GetSelf()
	if len(ue.Cdr) == 0 && self.UePool.CompareAndDelete(ue.Supi, ue) {
		if self.RatingSessionIdGenerator != nil {
			self.RatingSessionIdGenerator.FreeID(int64(ue.RateSessionId))
		}
		if self.AccountSessionIdGenerator != nil {
			self.AccountSessionIdGenerator.FreeID(int64(ue.AcctSessionId))
		}
	}
}

func (p *Processor) expireChargingRequest(record charging.Record) {
	// The original usage remains readable for manual reconciliation; do not
	// describe an unknown account result as either a debit or a refund.
	plan, err := json.Marshal(record.SettlementPlan)
	if err != nil {
		logger.ChargingdataPostLog.Errorf("Encode abandoned settlement ref=%s: %v", record.Session, err)
	}
	logger.ChargingdataPostLog.Errorf(
		"Abandon uncertain charging operation ref=%s sequence=%d operation=%s reason=%s request=%s plan=%s",
		record.Session, record.Sequence, record.Operation, record.Failure, record.Request, plan)

	var data models.Chf_ConvCharging_ChargingDataRequest
	if err = json.Unmarshal(record.Request, &data); err == nil {
		if ue, ok := chf_context.GetSelf().ChfUeFindBySupi(data.SubscriberIdentifier); ok {
			ue.CULock.Lock()
			if current := ue.Cdr[record.Session]; current != nil {
				if err = p.CloseCDR(current, false); err == nil {
					// abnormal release; settlement is not confirmed
					current.ChargingFunctionRecord.CauseForRecClosing.Value = cdrCauseAbnormalRelease
					// Write it as completed history before the resource is retired.
					if ue.CDRProgress == nil {
						ue.CDRProgress = make(map[string]charging.CDRProgress)
					}
					progress := ue.CDRProgress[record.Session]
					progress.Closed = true
					ue.CDRProgress[record.Session] = progress
					err = p.flushCDRs(ue)
				}
				if err != nil {
					logger.ChargingdataPostLog.Errorf("Write abandoned CDR ref=%s: %v", record.Session, err)
				}
				retireChargingResource(ue, record.Session)
			}
			ue.CULock.Unlock()
		}
	}
	// Remove the fence only AFTER the resource is gone. Late retries then fail
	// resource validation instead of repeating an ambiguous account operation.
	p.requests.Retire(record.Session)
}
