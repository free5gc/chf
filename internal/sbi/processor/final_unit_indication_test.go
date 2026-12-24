package processor

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/openapi/models"
)

// TS 32.291 Table 6.1.6.2.1.12-1 makes finalUnitAction mandatory inside
// finalUnitIndication, so the indication is sent only with the final units and
// then carries its action. A zero grant after exhaustion carries none, so the
// SMF applies its default termination action (TS 32.255 5.2.1.8).
func TestFinalUnitIndicationOnlyWithFinalUnits(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	reservations := 0
	p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
		*charging_datatype.AccountDebitResponse, error,
	) {
		response, err := grantQuotaRequest(ue, account)
		if response.MultipleServicesCreditControl != nil {
			reservations++
			if reservations == 2 {
				response.MultipleServicesCreditControl.GrantedServiceUnit.CCTotalOctets = 50
				response.MultipleServicesCreditControl.FinalUnitIndication = &charging_datatype.FinalUnitIndication{
					FinalUnitAction: charging_datatype.TERMINATE,
				}
			}
		}
		return response, err
	}
	update := func(used int32) map[string]json.RawMessage {
		t.Helper()
		request.InvocationSequenceNumber++
		request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", used, true)}
		recorder := chargingAPIResponse(t, p, request, ref, chargingUpdateOperation)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var body struct {
			MultipleUnitInformation []map[string]json.RawMessage `json:"multipleUnitInformation"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		require.Len(t, body.MultipleUnitInformation, 1)
		return body.MultipleUnitInformation[0]
	}

	// An ordinary grant.
	info := update(0)
	require.JSONEq(t, `{"totalVolume":100,"uplinkVolume":100,"downlinkVolume":100}`, string(info["grantedUnit"]))
	requireNoFinalUnitIndication(t, info)

	// The last units of the balance.
	info = update(100)
	require.JSONEq(t, `{"totalVolume":50,"uplinkVolume":50,"downlinkVolume":50}`, string(info["grantedUnit"]))
	require.JSONEq(t, `{"finalUnitAction":"TERMINATE"}`, string(info["finalUnitIndication"]))

	// A zero grant after the balance is exhausted.
	info = update(50)
	require.JSONEq(t, `{}`, string(info["grantedUnit"]), "zero volumes are omitted")
	requireNoFinalUnitIndication(t, info)
}

func requireNoFinalUnitIndication(t *testing.T, info map[string]json.RawMessage) {
	t.Helper()
	indication, present := info["finalUnitIndication"]
	require.False(t, present, "unexpected finalUnitIndication: %s", indication)
}
