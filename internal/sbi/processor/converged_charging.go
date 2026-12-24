package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fiorix/go-diameter/diam/datatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/exp/constraints"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	"github.com/free5gc/chf/cdr/cdrType"
	"github.com/free5gc/chf/internal/cgf"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/chf/internal/util"
	Nchf_ConvergedCharging "github.com/free5gc/openapi/chf/ConvCharging"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/util/metrics/sbi"
)

func min[T constraints.Ordered](a, b T) T {
	if a < b {
		return a
	}
	return b
}

// maxReUnits is the largest value of the rating AVPs MonetaryQuota,
// ConsumedUnits, AllowedUnits and Price, which TS 32.296 clause 7.1.4.2
// types as Unsigned32.
const maxReUnits = math.MaxUint32

// monetaryUnits returns units × unitCost, saturated at math.MaxInt64, the
// largest balance the account function holds.
func monetaryUnits(units uint64, unitCost uint32) uint64 {
	hi, lo := bits.Mul64(units, uint64(unitCost))
	if hi != 0 || lo > math.MaxInt64 {
		return math.MaxInt64
	}
	return lo
}

// priceConsumedUnits prices consumedUnits with as many debit rating requests
// as the Unsigned32 ConsumedUnits and Price AVPs need, at most maxReUnits
// monetary units each, and returns the summed price, saturated at
// math.MaxInt64. It first reads the current unit cost with a debit request for
// zero units, which needs no division in the rating function, and fails
// instead of assuming a unit cost when the rating function does not answer.
func (p *Processor) priceConsumedUnits(
	ue *chf_context.ChfUe, rg int32, sur *charging_datatype.ServiceUsageRequest, consumedUnits uint64,
	ratings *[]charging.RatingExchange,
) (uint64, uint32, error) {
	chunk := uint64(maxReUnits)
	var cost uint32
	if consumedUnits > 0 {
		sur.ServiceRating = &charging_datatype.ServiceRating{
			ServiceIdentifier: datatype.Unsigned32(rg),
			RequestSubType:    charging_datatype.REQ_SUBTYPE_DEBIT,
		}
		response, err := p.captureServiceUsage(ue, sur, ratings)
		if err != nil {
			return 0, 0, err
		}
		cost, err = unitCostOf(response)
		if err != nil {
			return 0, 0, err
		}
		if cost > 1 {
			chunk /= uint64(cost)
		}
	}
	var price uint64
	for {
		units := min(consumedUnits, chunk)
		sur.ServiceRating = &charging_datatype.ServiceRating{
			ServiceIdentifier: datatype.Unsigned32(rg),
			ConsumedUnits:     datatype.Unsigned32(units),
			RequestSubType:    charging_datatype.REQ_SUBTYPE_DEBIT,
		}
		response, err := p.captureServiceUsage(ue, sur, ratings)
		if err != nil {
			return 0, 0, err
		}
		if response.ServiceRating == nil {
			return 0, 0, fmt.Errorf("rating response is missing service rating")
		}
		price = min(price+uint64(response.ServiceRating.Price), math.MaxInt64)
		consumedUnits -= units
		if consumedUnits == 0 || price == math.MaxInt64 {
			return price, cost, nil
		}
	}
}

func (p *Processor) NotifyRecharge(ueId string, rg int32) {
	var reauthorizationDetails []models.Chf_ConvCharging_ReauthorizationDetails

	self := chf_context.GetSelf()
	ue, ok := self.ChfUeFindBySupi(ueId)
	if !ok {
		logger.NotifyEventLog.Errorf("Do not find charging data for UE: %s", ueId)
		return
	}

	ue.CULock.Lock()
	active, rechargeErr := p.rechargeQuotas(ue, rg)
	// Deduplicate UPFs by resource, even when resources share a callback.
	refs := make(map[string]struct{})
	for key, state := range ue.Quotas {
		if key.RatingGroup == rg && !state.Closed {
			refs[key.ChargingDataRef] = struct{}{}
		}
	}
	ue.CULock.Unlock()
	if rechargeErr != nil {
		logger.NotifyEventLog.Errorf("Queue quota recharge: %v", rechargeErr)
		return
	}
	if !active {
		return
	}
	reauthorizationDetails = append(reauthorizationDetails, models.Chf_ConvCharging_ReauthorizationDetails{
		RatingGroup: rg,
	})

	notifyRequest := models.Chf_ConvCharging_ChargingNotifyRequest{
		NotificationType:       models.Chf_ConvCharging_NotificationType_REAUTHORIZATION,
		ReauthorizationDetails: reauthorizationDetails,
	}

	// An earlier callback can block while other resources update or release.
	for ref := range refs {
		if uri := rechargeNotificationURI(ue, ref, rg); uri != "" {
			p.SendChargingNotification(uri, notifyRequest)
		}
	}
}

// TS 32.290 Table 7.1 requires the latest callback URI at notification time.
// Resolve it under the UE lock, then release the lock before HTTP delivery.
func rechargeNotificationURI(ue *chf_context.ChfUe, ref string, rg int32) string {
	ue.CULock.Lock()
	defer ue.CULock.Unlock()

	if ue.Cdr[ref] == nil || ue.CDRProgress[ref].Closed {
		return ""
	}
	for key, state := range ue.Quotas {
		if key.ChargingDataRef == ref && key.RatingGroup == rg && !state.Closed {
			return ue.NotifyURIs[ref]
		}
	}
	return ""
}

func (p *Processor) SendChargingNotification(
	notifyUri string, notifyRequest models.Chf_ConvCharging_ChargingNotifyRequest,
) {
	client := util.GetNchfChargingNotificationCallbackClient()
	logger.NotifyEventLog.Warn("Send Charging Notification  to SMF: uri: ", notifyUri)
	chargingNotifyRequest := &Nchf_ConvergedCharging.NullChargingNotificationRequest{
		RequestBody: &notifyRequest,
	}

	_, err := client.DefaultApi.NullChargingNotification(context.Background(), notifyUri, chargingNotifyRequest)
	if err != nil {
		logger.NotifyEventLog.Warnf("Charging Notification Failed[%s]", err.Error())
		return
	}

	logger.NotifyEventLog.Tracef("Charging Notification Success")
}

func (p *Processor) HandleChargingdataInitial(
	c *gin.Context,
	chargingdata models.Chf_ConvCharging_ChargingDataRequest, sequenceMissing bool,
) {
	logger.ChargingdataPostLog.Infof("HandleChargingdataInitial")

	response, locationURI, problemDetails := p.ChargingDataCreate(chargingdata, sequenceMissing)

	if response != nil {
		c.Header("Location", locationURI)
		c.JSON(http.StatusCreated, response)
		return
	} else if problemDetails != nil {
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}
	problemDetails = &models.ProblemDetails{
		Status: http.StatusForbidden,
		Cause:  "UNSPECIFIED",
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
	c.JSON(int(problemDetails.Status), problemDetails)
}

func (p *Processor) HandleChargingdataUpdate(
	c *gin.Context,
	chargingdata models.Chf_ConvCharging_ChargingDataRequest,
	chargingSessionId string, sequenceMissing bool,
) {
	logger.ChargingdataPostLog.Infof("HandleChargingdataUpdate")

	response, problemDetails := p.chargingDataUpdate(chargingdata, chargingSessionId, sequenceMissing)

	if response != nil {
		c.JSON(http.StatusOK, response)
		return
	} else if problemDetails != nil {
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}
	problemDetails = &models.ProblemDetails{
		Status: http.StatusForbidden,
		Cause:  "UNSPECIFIED",
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
	c.JSON(int(problemDetails.Status), problemDetails)
}

func (p *Processor) HandleChargingdataRelease(
	c *gin.Context,
	chargingdata models.Chf_ConvCharging_ChargingDataRequest,
	chargingSessionId string, sequenceMissing bool,
) {
	logger.ChargingdataPostLog.Infof("HandleChargingdateRelease")

	problemDetails := p.chargingDataRelease(chargingdata, chargingSessionId, sequenceMissing)
	if problemDetails == nil {
		c.Status(http.StatusNoContent)
		return
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
	c.JSON(int(problemDetails.Status), problemDetails)
}

func (p *Processor) ChargingDataCreate(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, sequenceMissing bool,
) (
	*models.Chf_ConvCharging_ChargingDataResponse,
	string, *models.ProblemDetails,
) {
	var responseBody models.Chf_ConvCharging_ChargingDataResponse
	var chargingSessionId string

	if problemDetails := util.ValidateChargingDataCreateRequest(chargingData); problemDetails != nil {
		return nil, "", problemDetails
	}

	self := chf_context.GetSelf()
	ueId := chargingData.SubscriberIdentifier

	// Open CDR
	// ChargingDataRef(charging session id):
	// A unique identifier for a charging data resource in a PLMN
	// Use a unique identity for each charging resource.
	ue, err := self.NewCHFUe(ueId)
	if err != nil {
		logger.ChargingdataPostLog.Errorf("New CHFUe error %s", err)
		problemDetails := &models.ProblemDetails{
			Status: http.StatusBadRequest,
		}
		return nil, "", problemDetails
	}

	ue.CULock.Lock()
	for {
		if current, ok := self.ChfUeFindBySupi(ueId); ok && current == ue {
			break
		}
		ue.CULock.Unlock()
		ue, err = self.NewCHFUe(ueId)
		if err != nil {
			return nil, "", chargingProblem(err)
		}
		ue.CULock.Lock()
	}
	defer ue.CULock.Unlock()

	consumerId := chargingData.NfConsumerIdentification.NFName
	chargingSessionId = ueId + "-" + consumerId + "-" + uuid.NewString()
	created := false
	defer func() {
		if !created {
			retireChargingResource(ue, chargingSessionId)
		}
	}()
	cdr, err := p.OpenCDR(chargingData, ue, chargingSessionId, false)
	if err != nil {
		logger.ChargingdataPostLog.Errorf("OpenCDR failed: %v", err)
		problemDetails := &models.ProblemDetails{
			Status: http.StatusBadRequest,
		}
		return nil, "", problemDetails
	}

	err = p.UpdateCDR(cdr, chargingData)
	if err != nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusBadRequest,
		}
		return nil, "", problemDetails
	}

	if chargingData.OneTimeEvent {
		err = p.CloseCDR(cdr, false)
		if err != nil {
			problemDetails := &models.ProblemDetails{
				Status: http.StatusBadRequest,
			}
			return nil, "", problemDetails
		}
	}

	ue.Cdr[chargingSessionId] = cdr
	if ue.CDRProgress == nil {
		ue.CDRProgress = make(map[string]charging.CDRProgress)
	}
	progress := charging.CDRProgress{Closed: chargingData.OneTimeEvent}
	if sequenceMissing && legacySMFInvocation(chargingData) {
		progress.LegacyTime = chargingData.InvocationTimeStamp.UTC()
	}
	ue.CDRProgress[chargingSessionId] = progress
	if err = mergeCDRRecords(ue, []*cdrType.CHFRecord{cdr}); err != nil {
		return nil, "", chargingProblem(err)
	}
	if err = p.flushCDRs(ue); err != nil {
		return nil, "", chargingProblem(err)
	}

	// CDR Transfer
	err = cgf.SendCDR(chargingData.SubscriberIdentifier)
	if err != nil {
		logger.ChargingdataPostLog.Errorf("Charging gateway fail to send CDR to billing domain %v", err)
	}

	logger.ChargingdataPostLog.Infof("Open CDR for UE %s", ueId)

	// build response
	logger.ChargingdataPostLog.Infof("NewChfUe %s", ueId)
	locationURI := self.Url + "/nchf-convergedcharging/v3/chargingdata/" + chargingSessionId
	timeStamp := time.Now()

	responseBody.InvocationTimeStamp = &timeStamp
	responseBody.InvocationSequenceNumber = chargingData.InvocationSequenceNumber

	created = true
	if chargingData.OneTimeEvent {
		retireChargingResource(ue, chargingSessionId)
	} else {
		ue.SetNotifyURI(chargingSessionId, chargingData.NotifyUri)
	}
	return &responseBody, locationURI, nil
}

func (p *Processor) ChargingDataUpdate(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string,
) (*models.Chf_ConvCharging_ChargingDataResponse, *models.ProblemDetails) {
	return p.chargingDataUpdate(chargingData, chargingSessionId, false)
}

func (p *Processor) chargingDataUpdate(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string, sequenceMissing bool,
) (*models.Chf_ConvCharging_ChargingDataResponse, *models.ProblemDetails) {
	record, problem := p.beginChargingRequest(chargingData, chargingSessionId, chargingUpdateOperation, sequenceMissing)
	if problem != nil {
		return nil, problem
	}
	// Only a replay needs decoding; a fresh request returns the response built below.
	if record.State == charging.Succeeded {
		var response models.Chf_ConvCharging_ChargingDataResponse
		if err := json.Unmarshal(record.Result.Body, &response); err != nil {
			return nil, chargingProblem(err)
		}
		return &response, nil
	}

	ue, problem := p.findChargingUE(chargingData.SubscriberIdentifier, record)
	if problem != nil {
		return nil, problem
	}

	ue.CULock.Lock()
	defer ue.CULock.Unlock()

	if ue.Cdr[chargingSessionId] == nil {
		return nil, p.rejectChargingRequest(record, missingChargingSession(chargingSessionId))
	}
	if ue.CDRProgress[chargingSessionId].Closed && ue.CDRProgress[chargingSessionId].EventID != record.ID {
		return nil, p.rejectChargingRequest(record, missingChargingSession(chargingSessionId))
	}
	if ownershipProblem := validateQuotaOwners(ue, chargingData, chargingSessionId); ownershipProblem != nil {
		return nil, p.rejectChargingRequest(record, ownershipProblem)
	}

	if problem = p.validateChargingSequence(ue, record); problem != nil {
		return nil, problem
	}
	applyPendingRecharges(ue, record)

	// Online charging: Rate, Account, Reservation
	var missing []chargingGap
	responseBody, partialRecord, reservationErr := p.BuildConvergedChargingDataUpdateResopone(
		chargingData, chargingSessionId, record, &missing)
	if reservationErr != nil {
		return nil, p.failChargingRequest(record, reservationErr)
	}
	if len(missing) > 0 {
		if !record.Retry && len(record.SettlementPlan.Outcomes) == 0 {
			// Nothing was settled: CHARGING_FAILED without any effect.
			return nil, p.failChargingRequest(record, missing[0].Err)
		}
		// Missing data does not appear by retrying. Settle the other rating
		// groups and report each missing one, so the invocation completes and
		// the session is not fenced.
		for _, gap := range missing {
			responseBody.MultipleUnitInformation = append(responseBody.MultipleUnitInformation,
				gap.unitInformation())
		}
	}

	if err := p.applyChargingCDR(ue, record, partialRecord, false); err != nil {
		return nil, p.failChargingRequest(record, err)
	}

	err := cgf.SendCDR(chargingData.SubscriberIdentifier)
	if err != nil {
		logger.ChargingdataPostLog.Errorf("Charging gateway fail to send CDR to billing domain %v", err)
	}

	timeStamp := time.Now()
	responseBody.InvocationTimeStamp = &timeStamp
	responseBody.InvocationSequenceNumber = chargingData.InvocationSequenceNumber

	body, encodeErr := json.Marshal(responseBody)
	if encodeErr != nil {
		return nil, p.failChargingRequest(record, encodeErr)
	}
	// TS 32.291 §6.1.5.2.2: an Update may replace the callback. Keep the old URI
	// while a failed CDR write awaits a retry of the same invocation.
	ue.SetNotifyURI(chargingSessionId, chargingData.NotifyUri)
	p.requests.Finish(record, charging.Result{Status: http.StatusOK, Body: body}, charging.Succeeded)
	for key, state := range ue.Quotas {
		if state.Closed {
			delete(ue.Quotas, key)
			delete(ue.PendingRecharges, key)
		}
	}
	return &responseBody, nil
}

func (p *Processor) ChargingDataRelease(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string,
) *models.ProblemDetails {
	return p.chargingDataRelease(chargingData, chargingSessionId, false)
}

func (p *Processor) chargingDataRelease(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string, sequenceMissing bool,
) *models.ProblemDetails {
	record, problem := p.beginChargingRequest(chargingData, chargingSessionId, chargingReleaseOperation, sequenceMissing)
	if problem != nil {
		return problem
	}
	if record.State == charging.Succeeded {
		return nil
	}

	ue, problem := p.findChargingUE(chargingData.SubscriberIdentifier, record)
	if problem != nil {
		return problem
	}

	ue.CULock.Lock()
	defer ue.CULock.Unlock()

	if ue.Cdr[chargingSessionId] == nil {
		return p.rejectChargingRequest(record, missingChargingSession(chargingSessionId))
	}
	if ue.CDRProgress[chargingSessionId].Closed && ue.CDRProgress[chargingSessionId].EventID != record.ID {
		return p.rejectChargingRequest(record, missingChargingSession(chargingSessionId))
	}
	if ownershipProblem := validateQuotaOwners(ue, chargingData, chargingSessionId); ownershipProblem != nil {
		return p.rejectChargingRequest(record, ownershipProblem)
	}
	if problem = p.validateChargingSequence(ue, record); problem != nil {
		return problem
	}
	applyPendingRecharges(ue, record)
	var missing []chargingGap
	if _, _, err := p.sessionChargingReservation(chargingData, chargingSessionId, record, &missing); err != nil {
		return p.failChargingRequest(record, err)
	}

	// TS 32.290 5.5.3: the session ends regardless. Settle and close what can be
	// settled; rating groups without data are reported as an abnormal release.
	if err := p.applyChargingCDR(ue, record, false, len(missing) > 0); err != nil {
		return p.failChargingRequest(record, err)
	}

	if err := cgf.SendCDR(chargingData.SubscriberIdentifier); err != nil {
		logger.ChargingdataPostLog.Errorf("Send final CDR (local output retained): %v", err)
	}
	if len(missing) > 0 {
		// Final: the resource is closed, so a retry replays this answer.
		groups := make([]int32, 0, len(missing))
		for _, gap := range missing {
			groups = append(groups, gap.RatingGroup)
		}
		problem = p.rejectChargingRequest(record, chargingFailed(fmt.Errorf(
			"%w: rating groups %v were not settled; other usage was settled and the CDR closed",
			charging.ErrChargingDataNotFound, groups)))
		retireChargingResource(ue, chargingSessionId)
		return problem
	}
	p.requests.Finish(record, charging.Result{Status: http.StatusNoContent}, charging.Succeeded)
	retireChargingResource(ue, chargingSessionId)
	return nil
}

func (p *Processor) BuildOnlineChargingDataCreateResopone(
	ue *chf_context.ChfUe, chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string,
) (models.Chf_ConvCharging_ChargingDataResponse, error) {
	logger.ChargingdataPostLog.Info("In Build Online Charging Data Create Resopone")

	multipleUnitInformation, _, err := p.sessionChargingReservation(chargingData, chargingSessionId, nil, nil)
	if err == nil {
		ue.SetNotifyURI(chargingSessionId, chargingData.NotifyUri)
	}

	responseBody := models.Chf_ConvCharging_ChargingDataResponse{
		MultipleUnitInformation: multipleUnitInformation,
	}

	return responseBody, err
}

func (p *Processor) BuildConvergedChargingDataUpdateResopone(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string, record *charging.Record,
	missing *[]chargingGap,
) (models.Chf_ConvCharging_ChargingDataResponse, bool, error) {
	logger.ChargingdataPostLog.Info("In BuildConvergedChargingDataUpdateResopone")

	multipleUnitInformation, partialRecord, err := p.sessionChargingReservation(
		chargingData, chargingSessionId, record, missing)

	responseBody := models.Chf_ConvCharging_ChargingDataResponse{
		MultipleUnitInformation: multipleUnitInformation,
	}

	return responseBody, partialRecord, err
}

func (p *Processor) getUnitCost(
	ue *chf_context.ChfUe, rg int32, sur *charging_datatype.ServiceUsageRequest,
	ratings *[]charging.RatingExchange,
) (uint32, error) {
	if sur == nil {
		return 0, fmt.Errorf("service usage request is nil")
	}
	sur.ServiceRating = &charging_datatype.ServiceRating{
		ServiceIdentifier: datatype.Unsigned32(rg),
		MonetaryQuota:     0,
		RequestSubType:    charging_datatype.REQ_SUBTYPE_RESERVE,
	}
	response, err := p.captureServiceUsage(ue, sur, ratings)
	if err != nil {
		return 0, err
	}
	return unitCostOf(response)
}

func unitCostOf(response *charging_datatype.ServiceUsageResponse) (uint32, error) {
	if response == nil || response.ServiceRating == nil || response.ServiceRating.MonetaryTariff == nil ||
		response.ServiceRating.MonetaryTariff.RateElement == nil ||
		response.ServiceRating.MonetaryTariff.RateElement.UnitCost == nil {
		return 0, fmt.Errorf("rating response is missing unit cost")
	}
	cost := response.ServiceRating.MonetaryTariff.RateElement.UnitCost
	return uint32(cost.ValueDigits) * uint32(math.Pow10(int(cost.Exponent))), nil
}

// 32.296 6.2.2.3.1: Service usage request method with reservation
// chargingGap is an entry that could not be rated or debited because its
// rating or account data is missing. Its account request was refused.
type chargingGap struct {
	RatingGroup int32
	UPFID       string
	Err         error
}

// TS 32.291 6.1.6.3.14 ResultCode of one rating group in multipleUnitInformation.
// USER_UNKNOWN is "included for backwards compatibility, shall not be used";
// a missing account is an end-user restriction, END_USER_SERVICE_DENIED.
func (g chargingGap) unitInformation() models.Chf_ConvCharging_MultipleUnitInformation {
	code := models.Chf_ConvCharging_ResultCode_RATING_FAILED
	if errors.Is(g.Err, charging.ErrAccountNotFound) {
		code = models.Chf_ConvCharging_ResultCode_END_USER_SERVICE_DENIED
	}
	return models.Chf_ConvCharging_MultipleUnitInformation{
		ResultCode: code, RatingGroup: g.RatingGroup, UPFID: g.UPFID,
	}
}

// When missing is not nil, an entry without rating or account data is skipped
// and recorded; the other entries still settle.
func (p *Processor) sessionChargingReservation(
	chargingData models.Chf_ConvCharging_ChargingDataRequest, chargingSessionId string, record *charging.Record,
	missing *[]chargingGap,
) ([]models.Chf_ConvCharging_MultipleUnitInformation, bool, error) {
	var multipleUnitInformation []models.Chf_ConvCharging_MultipleUnitInformation
	var partialRecord bool
	var subscriberIdentifier *charging_datatype.SubscriptionId

	self := chf_context.GetSelf()
	supi := chargingData.SubscriberIdentifier

	ue, ok := self.ChfUeFindBySupi(supi)
	if !ok {
		logger.ChargingdataPostLog.Warnf("Do not find UE[%s]", supi)
		return nil, false, fmt.Errorf("charging UE %s not found", supi)
	}

	supiType := strings.Split(supi, "-")[0]
	switch supiType {
	case "imsi":
		subscriberIdentifier = &charging_datatype.SubscriptionId{
			SubscriptionIdType: charging_datatype.END_USER_IMSI,
			SubscriptionIdData: datatype.UTF8String(supi[5:]),
		}
	case "nai":
		subscriberIdentifier = &charging_datatype.SubscriptionId{
			SubscriptionIdType: charging_datatype.END_USER_NAI,
			SubscriptionIdData: datatype.UTF8String(supi[4:]),
		}
	case "gci":
		subscriberIdentifier = &charging_datatype.SubscriptionId{
			SubscriptionIdType: charging_datatype.END_USER_NAI,
			SubscriptionIdData: datatype.UTF8String(supi[4:]),
		}
	case "gli":
		subscriberIdentifier = &charging_datatype.SubscriptionId{
			SubscriptionIdType: charging_datatype.END_USER_NAI,
			SubscriptionIdData: datatype.UTF8String(supi[4:]),
		}
	}

	for unitUsageNum, unitUsage := range chargingData.MultipleUnitUsage {
		entryErr := func() error {
			if record != nil && record.SettlementPlan != nil &&
				len(record.SettlementPlan.Steps[strconv.Itoa(unitUsageNum)]) != 0 {
				info, partial, resumeErr := p.resumeSettlementEntry(ue, record, unitUsageNum)
				if resumeErr != nil {
					return resumeErr
				}
				multipleUnitInformation = append(multipleUnitInformation, info)
				partialRecord = partial
				return nil
			}
			var totalUsedUnit uint64
			var finalUnitIndication models.Chf_ConvCharging_FinalUnitIndication
			creditControl := false

			rg := unitUsage.RatingGroup
			key := charging.QuotaKey{ChargingDataRef: chargingSessionId, RatingGroup: rg, UPFID: unitUsage.UPFID}
			before, known := ue.Quotas[key]
			before.Known = known
			reservedQuota, ratingType, unitCost := before.Reserved, before.RatingType, before.UnitCost
			exhausted, closed := before.Exhausted, before.Closed
			if !before.Known {
				ratingType = charging_datatype.REQ_SUBTYPE_RESERVE
			}
			var ratings []charging.RatingExchange
			var accountRequest *charging_datatype.AccountDebitRequest
			var addGrantedUnits bool
			thresholdIndex := -1
			var previousThreshold uint64

			unitInformation := models.Chf_ConvCharging_MultipleUnitInformation{
				UPFID:               unitUsage.UPFID,
				FinalUnitIndication: &finalUnitIndication,
				RatingGroup:         rg,
			}

			for _, usedUnit := range unitUsage.UsedUnitContainer {
				switch usedUnit.QuotaManagementIndicator {
				case models.Chf_ConvCharging_QuotaManagementIndicator_OFFLINE_CHARGING:
					unitInformation.Triggers = append(unitInformation.Triggers,
						models.Chf_ConvCharging_Trigger{
							TriggerType:     models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD,
							TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
						},
					)

					unitInformation.VolumeQuotaThreshold = 30000000
					continue
				case models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING:
					creditControl = true

					for _, trigger := range chargingData.Triggers {
						// Check if partial record is needed
						partialRecord = true
						switch t := trigger; {
						case t == models.Chf_ConvCharging_Trigger{
							TriggerType:     models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT,
							TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
						}:
						case t.TriggerType == models.Chf_ConvCharging_TriggerType_MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS:
						case t.TriggerType == models.Chf_ConvCharging_TriggerType_MANAGEMENT_INTERVENTION:
						case t.TriggerType == models.Chf_ConvCharging_TriggerType_FINAL:
							partialRecord = false
						}
					}
					// calculate total used unit
					totalUsedUnit += min(usedUnit.TotalVolume, math.MaxUint64-totalUsedUnit)
				case models.Chf_ConvCharging_QuotaManagementIndicator_QUOTA_MANAGEMENT_SUSPENDED:
					logger.ChargingdataPostLog.Errorf("Current do not support QUOTA MANAGEMENT SUSPENDED")
				}
			}
			if !creditControl {
				logger.ChargingdataPostLog.Infof("Credit Control are not required for rating group: %d", rg)
				return nil
			}
			// In the independent-UPF model, omitting RequestedUnit ends this owner's
			// quota cycle. Other UPFs using the same RG keep their own reservations.
			if unitUsage.RequestedUnit == nil {
				ratingType = charging_datatype.REQ_SUBTYPE_DEBIT
				closed = true
				partialRecord = false
			} else if unitUsage.RequestedUnit.TotalVolume > 0 {
				// An explicit credit request starts/reuses this UPF's quota cycle.
				// Only a genuine ABMF final grant blocks further credit until recharge.
				if closed {
					exhausted = false
				}
				closed = false
				if !exhausted {
					ratingType = charging_datatype.REQ_SUBTYPE_RESERVE
				}
			}

			ccr := &charging_datatype.AccountDebitRequest{
				CcRequestType:  charging_datatype.UPDATE_REQUEST,
				OriginHost:     datatype.DiameterIdentity(self.AbmfCfg.OriginHost),
				OriginRealm:    datatype.DiameterIdentity(self.AbmfCfg.OriginRealm),
				EventTimestamp: datatype.Time(time.Now().UTC()),
				SubscriptionId: subscriberIdentifier,
				UserName:       datatype.OctetString(self.Name),
			}

			var invocation any = chargingData.InvocationSequenceNumber
			if record != nil && !record.LegacyTime.IsZero() {
				invocation = record.LegacyTime
			}
			accountID, identityErr := charging.Digest([]any{chargingSessionId, invocation, unitUsageNum})
			if identityErr != nil {
				return identityErr
			}
			// The immutable ID carries its issue time so an expired ABMF operation
			// cannot become a new debit by changing EventTimestamp after cache eviction.
			ccr.SessionId = datatype.UTF8String(fmt.Sprintf("chf;%d;%s", time.Time(ccr.EventTimestamp).Unix(), accountID))
			ccr.CcRequestNumber = 0

			sur := &charging_datatype.ServiceUsageRequest{
				SessionId:      datatype.UTF8String(strconv.Itoa(int(ue.RateSessionId))),
				OriginHost:     datatype.DiameterIdentity(self.RatingCfg.OriginHost),
				OriginRealm:    datatype.DiameterIdentity(self.RatingCfg.OriginRealm),
				ActualTime:     datatype.Time(time.Now().UTC()),
				SubscriptionId: subscriberIdentifier,
				UserName:       datatype.OctetString(self.Name),
			}

			switch ratingType {
			case charging_datatype.REQ_SUBTYPE_RESERVE:
				// If there is no requested unit, nothing to reserve / grant.
				if unitUsage.RequestedUnit == nil || unitUsage.RequestedUnit.TotalVolume <= 0 {
					logger.ChargingdataPostLog.Infof("No RequestedUnit for rating group: %d, skip granting", rg)
					return nil
				}
				var requestedQuota uint64

				cost, costErr := p.getUnitCost(ue, rg, sur, &ratings)
				if costErr != nil {
					return costErr
				}
				unitCost = cost

				var requestedTotalVolume uint64
				if unitUsage.RequestedUnit != nil {
					requestedTotalVolume = unitUsage.RequestedUnit.TotalVolume
				}

				usedQuota := monetaryUnits(totalUsedUnit, unitCost)
				requestedQuota = min(monetaryUnits(requestedTotalVolume, unitCost), maxReUnits)
				reservedQuota = max(reservedQuota, int64(usedQuota)-math.MaxInt64) - int64(usedQuota)

				if reservedQuota <= 0 {
					reserveQuota := min(uint64(-reservedQuota)+requestedQuota, math.MaxInt64)
					ccr.CcRequestType = charging_datatype.UPDATE_REQUEST
					ccr.RequestedAction = charging_datatype.DIRECT_DEBITING
					ccr.MultipleServicesCreditControl = &charging_datatype.MultipleServicesCreditControl{
						RatingGroup: datatype.Unsigned32(rg),
						RequestedServiceUnit: &charging_datatype.RequestedServiceUnit{
							CCTotalOctets: datatype.Unsigned64(reserveQuota),
						},
					}

					accountRequest = ccr
					addGrantedUnits = true
				}

				sur.ServiceRating = &charging_datatype.ServiceRating{
					ServiceIdentifier: datatype.Unsigned32(rg),
					MonetaryQuota:     datatype.Unsigned32(requestedQuota),
					RequestSubType:    charging_datatype.REQ_SUBTYPE_RESERVE,
				}

				// Retrieve and save the tarrif for pricing the next usage
				serviceUsageRsp, err := p.captureServiceUsage(ue, sur, &ratings)
				if err != nil {
					return fmt.Errorf("rating operation: %w", err)
				}

				cost, costErr = p.getUnitCost(ue, rg, sur, &ratings)
				if costErr != nil {
					return costErr
				}
				unitCost = cost

				if serviceUsageRsp == nil || serviceUsageRsp.ServiceRating == nil {
					return fmt.Errorf("rating response is missing service rating")
				}
				grantedUnit := min(uint64(serviceUsageRsp.ServiceRating.AllowedUnits), requestedTotalVolume)

				if ratingType == charging_datatype.REQ_SUBTYPE_RESERVE {
					thresholdIndex = len(unitInformation.Triggers)
					previousThreshold = unitInformation.VolumeQuotaThreshold
					unitInformation.Triggers = append(unitInformation.Triggers,
						models.Chf_ConvCharging_Trigger{
							TriggerType:     models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD,
							TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
						},
					)

					unitInformation.VolumeQuotaThreshold = uint64(float32(grantedUnit) * ue.VolumeThresholdRate)
				}

				unitInformation.Triggers = append(unitInformation.Triggers,
					models.Chf_ConvCharging_Trigger{
						TriggerType:     models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED,
						TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
					},
				)

				unitInformation.GrantedUnit = &models.Chf_ConvCharging_GrantedUnit{
					TotalVolume:    grantedUnit,
					DownlinkVolume: grantedUnit,
					UplinkVolume:   grantedUnit,
				}
				logger.ChargingdataPostLog.Tracef("granted Unit: %d", unitInformation.GrantedUnit.TotalVolume)

				// The timer of VolumeLimit is remain in SMF
				if ue.VolumeLimit != 0 {
					unitInformation.Triggers = append(unitInformation.Triggers,
						models.Chf_ConvCharging_Trigger{
							TriggerType:     models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT,
							TriggerCategory: models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT,
							VolumeLimit:     ue.VolumeLimit,
						},
					)
				}

				// VolumeLimit for PDU session only need to add once
				if ue.VolumeLimitPDU != 0 && unitUsageNum == 0 {
					unitInformation.Triggers = append(unitInformation.Triggers,
						models.Chf_ConvCharging_Trigger{
							TriggerType:     models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT,
							TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
							VolumeLimit:     ue.VolumeLimitPDU,
						},
					)
				}

				// The timer of QuotaValidityTime is remain in UPF
				if ue.QuotaValidityTime != 0 {
					unitInformation.Triggers = append(unitInformation.Triggers,
						models.Chf_ConvCharging_Trigger{
							TriggerType:     models.Chf_ConvCharging_TriggerType_VALIDITY_TIME,
							TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
						},
					)
					unitInformation.ValidityTime = ue.QuotaValidityTime
				}

			case charging_datatype.REQ_SUBTYPE_DEBIT:
				logger.ChargingdataPostLog.Info("Debit mode, will not grant unit")
				// retrieved tarrif for final pricing
				price, cost, err := p.priceConsumedUnits(ue, rg, sur, totalUsedUnit, &ratings)
				if err != nil {
					return fmt.Errorf("rating operation: %w", err)
				}
				if totalUsedUnit > 0 {
					unitCost = cost
				}
				logger.ChargingdataPostLog.Tracef(
					"price %+v, reservedQuota: %+v", price, reservedQuota)

				if int64(price) < reservedQuota {
					reservedRemained := reservedQuota - int64(price)
					ccr.RequestedAction = charging_datatype.REFUND_ACCOUNT
					ccr.MultipleServicesCreditControl = &charging_datatype.MultipleServicesCreditControl{
						RatingGroup: datatype.Unsigned32(rg),
						RequestedServiceUnit: &charging_datatype.RequestedServiceUnit{
							CCTotalOctets: datatype.Unsigned64(reservedRemained),
						},
					}
				} else {
					// The final consumed quota exceed the reserved quota
					// Deduct the extra consumed quota from the user account
					extraConsumed := uint64(price)
					if reservedQuota < 0 {
						extraConsumed = min(extraConsumed+uint64(-(reservedQuota+1))+1, math.MaxInt64)
					} else {
						extraConsumed -= uint64(reservedQuota)
					}
					ccr.RequestedAction = charging_datatype.DIRECT_DEBITING
					ccr.CcRequestType = charging_datatype.TERMINATION_REQUEST
					ccr.MultipleServicesCreditControl = &charging_datatype.MultipleServicesCreditControl{
						RatingGroup: datatype.Unsigned32(rg),
						UsedServiceUnit: &charging_datatype.UsedServiceUnit{
							CCTotalOctets: datatype.Unsigned64(extraConsumed),
						},
					}
				}

				accountRequest = ccr
				reservedQuota = 0

				unitInformation.Triggers = append(unitInformation.Triggers,
					models.Chf_ConvCharging_Trigger{
						TriggerType:     models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED,
						TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
					},
				)
				unitInformation.GrantedUnit = &models.Chf_ConvCharging_GrantedUnit{
					TotalVolume:    0,
					DownlinkVolume: 0,
					UplinkVolume:   0,
				}
			}
			step := &charging.SettlementStep{
				UsageIndex: unitUsageNum, QuotaKey: key, RatingGroup: rg, UPFID: unitUsage.UPFID,
				Before: before, Planned: charging.QuotaState{
					Known: true, Reserved: reservedQuota, RatingType: ratingType, UnitCost: unitCost,
					Exhausted: exhausted, Closed: closed,
				},
				Ratings: ratings, AccountRequest: accountRequest, AddGrantedUnits: addGrantedUnits,
				UnitInformation: unitInformation, PartialRecord: partialRecord,
				ThresholdRate: ue.VolumeThresholdRate, AdjustThreshold: thresholdIndex >= 0,
			}
			if addGrantedUnits {
				// Freeze both response branches before ABMF can return a final grant.
				finalInformation := unitInformation
				finalInformation.FinalUnitIndication = &models.Chf_ConvCharging_FinalUnitIndication{
					FinalUnitAction: models.Chf_ConvCharging_FinalUnitAction_TERMINATE,
				}
				finalInformation.Triggers = append([]models.Chf_ConvCharging_Trigger(nil), unitInformation.Triggers...)
				if thresholdIndex >= 0 {
					finalInformation.Triggers = append(finalInformation.Triggers[:thresholdIndex],
						finalInformation.Triggers[thresholdIndex+1:]...)
					finalInformation.VolumeQuotaThreshold = previousThreshold
				}
				step.FinalUnitInformation = &finalInformation
			}
			if err := p.saveSettlementStep(record, step); err != nil {
				return err
			}
			outcome, executeErr := p.executeSettlementStep(ue, step)
			if executeErr != nil {
				return executeErr
			}
			unitInformation = outcome.UnitInformation

			if err := p.saveSettlementOutcome(record, unitUsageNum, outcome); err != nil {
				return err
			}
			if ue.Quotas == nil {
				ue.Quotas = make(map[charging.QuotaKey]charging.QuotaState)
			}
			after := outcome.After
			if record != nil {
				var applyErr error
				after, applyErr = p.applyQuota(record, unitUsageNum)
				if applyErr != nil {
					return applyErr
				}
			}
			ue.Quotas[key] = after
			multipleUnitInformation = append(multipleUnitInformation, unitInformation)
			return nil
		}()
		if entryErr != nil {
			if missing == nil || !errors.Is(entryErr, charging.ErrChargingDataNotFound) {
				return nil, false, entryErr
			}
			// A final report settles every other entry. This one cannot be rated
			// or debited, and its account request was refused, so drop its step.
			logger.ChargingdataPostLog.Errorf("Settle without rating group %d: %v", unitUsage.RatingGroup, entryErr)
			*missing = append(*missing, chargingGap{
				RatingGroup: unitUsage.RatingGroup, UPFID: unitUsage.UPFID, Err: entryErr,
			})
			if record != nil && record.SettlementPlan != nil {
				delete(record.SettlementPlan.Steps, strconv.Itoa(unitUsageNum))
			}
		}
	}

	return multipleUnitInformation, partialRecord, nil
}
