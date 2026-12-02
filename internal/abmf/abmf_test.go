package abmf

import (
	"bytes"
	"testing"

	"github.com/fiorix/go-diameter/diam"
	"github.com/fiorix/go-diameter/diam/dict"
	"github.com/stretchr/testify/require"

	charging_code "github.com/free5gc/chf/ccs_diameter/code"
	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	charging_dict "github.com/free5gc/chf/ccs_diameter/dict"
	"github.com/free5gc/chf/internal/charging"
)

func TestAccountWireAnswerRejectsFailureAndStaleResponse(t *testing.T) {
	require.NoError(t, dict.Default.Load(bytes.NewReader([]byte(charging_dict.AbmfDictionary))))
	request := &charging_datatype.AccountDebitRequest{
		SessionId: "operation-7", CcRequestNumber: 7,
		CcRequestType:                 charging_datatype.UPDATE_REQUEST,
		MultipleServicesCreditControl: &charging_datatype.MultipleServicesCreditControl{RatingGroup: 10},
	}
	for _, kind := range []string{"success", "failure", "missing account", "too busy", "session", "sequence", "type"} {
		t.Run(kind, func(t *testing.T) {
			response := &charging_datatype.AccountDebitResponse{
				SessionId: request.SessionId, CcRequestNumber: 7,
				CcRequestType: request.CcRequestType, ResultCode: diam.Success,
			}
			code := uint32(diam.Success)
			if kind == "failure" {
				code = diam.UnableToComply
				response.ResultCode = diam.UnableToComply
			}
			switch kind {
			case "missing account":
				code = charging_code.DiameterUserUnknown
				response.ResultCode = charging_code.DiameterUserUnknown
			case "too busy":
				code = diam.TooBusy
				response.ResultCode = diam.TooBusy
			case "session":
				response.SessionId = "old-operation"
			case "sequence":
				response.CcRequestNumber++
			case "type":
				response.CcRequestType = charging_datatype.TERMINATION_REQUEST
			}
			message := diam.NewRequest(charging_code.ABMF_CreditControl, charging_code.Re_interface, dict.Default).Answer(code)
			require.NoError(t, message.Marshal(response))
			decoded, err := decodeAccountAnswer(request, message)
			if kind == "success" {
				require.NoError(t, err)
				require.Equal(t, request.SessionId, decoded.SessionId)
			} else {
				require.Error(t, err)
				if kind == "missing account" {
					require.ErrorIs(t, err, charging.ErrChargingDataNotFound)
				} else {
					require.NotErrorIs(t, err, charging.ErrChargingDataNotFound)
				}
				if kind == "too busy" {
					require.ErrorIs(t, err, charging.ErrCongested)
				} else {
					require.NotErrorIs(t, err, charging.ErrCongested)
				}
				require.Nil(t, decoded)
			}
		})
	}
}
