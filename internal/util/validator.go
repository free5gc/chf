package util

import (
	"fmt"
	"net/http"

	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/openapi/models"
)

func ValidateChargingDataCreateRequest(
	chargingData models.Chf_ConvCharging_ChargingDataRequest,
) *models.ProblemDetails {
	if chargingData.NfConsumerIdentification == nil {
		detail := "nFConsumerIdentification is not presented"
		logger.ChargingdataPostLog.Warnln(detail)
		return &models.ProblemDetails{
			Title:  "Malformed request syntax",
			Status: http.StatusBadRequest,
			Detail: detail,
			Cause:  "MANDATORY_IE_MISSING",
		}
	}
	// TS 32.290 clause 5.5.1.2: an Initial numbered other than 0 or 1 is
	// faulty. An Initial without the number decodes as 0 and is accepted.
	// A one-time Event comes through the same create and is not checked.
	if n := chargingData.InvocationSequenceNumber; !chargingData.OneTimeEvent && n != 0 && n != 1 {
		detail := fmt.Sprintf("invocationSequenceNumber %d: an Initial is numbered 0 or 1", n)
		logger.ChargingdataPostLog.Warnln(detail)
		return &models.ProblemDetails{
			Title:         http.StatusText(http.StatusBadRequest),
			Status:        http.StatusBadRequest,
			Detail:        detail,
			Cause:         "MANDATORY_IE_INCORRECT",
			InvalidParams: []models.InvalidParam{{Param: "/invocationSequenceNumber", Reason: detail}},
		}
	}

	return nil
}
