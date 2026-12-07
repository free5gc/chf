package util

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
)

func TestValidateChargingDataCreateRequest(t *testing.T) {
	testCases := []struct {
		description    string
		chargingData   models.Chf_ConvCharging_ChargingDataRequest
		expectProblem  bool
		expectedStatus int
		expectedCause  string
	}{
		{
			description: "TC1: missing nFConsumerIdentification should fail",
			chargingData: models.Chf_ConvCharging_ChargingDataRequest{
				SubscriberIdentifier:     "imsi-208930000000003",
				ChargingId:               1,
				InvocationSequenceNumber: 1,
			},
			expectProblem:  true,
			expectedStatus: http.StatusBadRequest,
			expectedCause:  "MANDATORY_IE_MISSING",
		},
		{
			description: "TC2: present nFConsumerIdentification should pass",
			chargingData: models.Chf_ConvCharging_ChargingDataRequest{
				SubscriberIdentifier: "imsi-208930000000003",
				ChargingId:           1,
				NfConsumerIdentification: &models.Chf_ConvCharging_NFIdentification{
					NFName:            "amf",
					NodeFunctionality: "SMF",
				},
				InvocationSequenceNumber: 1,
			},
			expectProblem: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			problem := ValidateChargingDataCreateRequest(tc.chargingData)
			if tc.expectProblem {
				require.NotNil(t, problem)
				require.Equal(t, tc.expectedStatus, int(problem.Status))
				require.Equal(t, tc.expectedCause, problem.Cause)
				return
			}

			require.Nil(t, problem)
		})
	}
}

func TestInitialInvocationSequenceNumber(t *testing.T) {
	for _, tc := range []struct {
		description string
		number      int32
		event       bool
		rejected    bool
	}{
		{description: "Initial numbered 0 is accepted", number: 0},
		{description: "Initial numbered 1 is accepted", number: 1},
		{description: "Initial numbered 2 is rejected", number: 2, rejected: true},
		{description: "Initial numbered -1 is rejected", number: -1, rejected: true},
		// Clause 5.5.1.2 names only the Initial.
		{description: "one-time Event numbered 2 is accepted", number: 2, event: true},
	} {
		t.Run(tc.description, func(t *testing.T) {
			problem := ValidateChargingDataCreateRequest(models.Chf_ConvCharging_ChargingDataRequest{
				SubscriberIdentifier: "imsi-208930000000003",
				NfConsumerIdentification: &models.Chf_ConvCharging_NFIdentification{
					NFName: "smf", NodeFunctionality: models.Chf_ConvCharging_NodeFunctionality_SMF,
				},
				InvocationSequenceNumber: tc.number,
				OneTimeEvent:             tc.event,
			})
			if !tc.rejected {
				require.Nil(t, problem)
				return
			}
			require.NotNil(t, problem)
			require.Equal(t, http.StatusBadRequest, int(problem.Status))
			require.Equal(t, "MANDATORY_IE_INCORRECT", problem.Cause)
			require.Equal(t, []models.InvalidParam{{
				Param: "/invocationSequenceNumber", Reason: problem.Detail,
			}}, problem.InvalidParams)
		})
	}
}

func TestInitialWithoutInvocationSequenceNumber(t *testing.T) {
	var request models.Chf_ConvCharging_ChargingDataRequest
	require.NoError(t, openapi.Deserialize(&request, []byte(`{
		"subscriberIdentifier": "imsi-208930000000003",
		"nfConsumerIdentification": {"nodeFunctionality": "SMF", "nFName": "smf"},
		"invocationTimeStamp": "2026-12-07T10:00:00Z"
	}`), "application/json"))
	require.Nil(t, ValidateChargingDataCreateRequest(request))
}
