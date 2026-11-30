package processor

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"

	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/chf/internal/testutil"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
)

func TestChargingNotificationWithoutOAuth(t *testing.T) {
	const baseURL = "http://smf.example"
	openapi.InterceptInnerHttp2Client(t, false)
	t.Cleanup(gock.Off)
	self := chf_context.GetSelf()
	previous := self.OAuth2Required
	self.OAuth2Required = true
	t.Cleanup(func() { self.OAuth2Required = previous })
	gock.New(baseURL).Post("/notify").AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
		_, present := req.Header["Authorization"]
		return !present, nil
	}).Reply(http.StatusNoContent)

	p := &Processor{}
	p.SendChargingNotification(baseURL+"/notify", models.Chf_ConvCharging_ChargingNotifyRequest{})
	require.True(t, gock.IsDone(), "expected notification without Authorization")
}

// Webconsole raises the balance of the live session record, then calls the
// recharge API. The CHF must ask the SMF to re-authorize the rating group and
// the next reservation must read the new balance.
func TestMongoChargingRechargeReauthorizesWithNewBalance(t *testing.T) {
	const baseURL = "http://smf.example"
	db := testutil.Mongo(t)
	p, request, ref := chargingRequestSession(t)
	useMongoQuotaAccount(t, p, db, request.SubscriberIdentifier, "50")
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 0, true)}
	response, problem := p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Equal(t, uint64(50), response.MultipleUnitInformation[0].GrantedUnit.TotalVolume)
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 0)

	_, err := db.Collection("policyData.ues.chargingData").UpdateOne(t.Context(),
		bson.M{"ueId": request.SubscriberIdentifier, "ratingGroup": 10},
		bson.M{"$set": bson.M{"quota": "200"}})
	require.NoError(t, err)

	openapi.InterceptInnerHttp2Client(t, false)
	t.Cleanup(gock.Off)
	gock.New(baseURL).Post("/notify").AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
		var body models.Chf_ConvCharging_ChargingNotifyRequest
		if decodeErr := json.NewDecoder(req.Body).Decode(&body); decodeErr != nil {
			return false, decodeErr
		}
		return body.NotificationType == models.Chf_ConvCharging_NotificationType_REAUTHORIZATION &&
			len(body.ReauthorizationDetails) == 1 && body.ReauthorizationDetails[0].RatingGroup == 10, nil
	}).Reply(http.StatusNoContent)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	ue.NotifyUri = baseURL + "/notify"
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	require.True(t, gock.IsDone(), "expected a REAUTHORIZATION notification")

	request.InvocationSequenceNumber++
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 50, true)}
	response, problem = p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Equal(t, uint64(100), response.MultipleUnitInformation[0].GrantedUnit.TotalVolume)
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 100)
}
