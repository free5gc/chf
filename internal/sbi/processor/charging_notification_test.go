package processor

import (
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"sync"
	"testing"

	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	"github.com/free5gc/chf/cdr/cdrType"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
)

const chargingNotificationBaseURL = "http://smf-notify.example"

type notificationResource struct {
	ref     string
	request models.Chf_ConvCharging_ChargingDataRequest
}

func notificationProcessor(t *testing.T) (*Processor, models.Chf_ConvCharging_ChargingDataRequest) {
	t.Helper()
	p, request, placeholder := chargingRequestSession(t)
	ue, ok := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	require.True(t, ok)
	delete(ue.Cdr, placeholder)
	ue.Records = nil
	p.accountDebit = grantQuotaRequest
	p.cdrWriter = func(string, []*cdrType.CHFRecord) error { return nil }
	request.InvocationSequenceNumber = 0
	request.MultipleUnitUsage = nil
	gock.OffAll()
	openapi.InterceptInnerHttp2Client(t, false)
	t.Cleanup(gock.OffAll)
	return p, request
}

func createNotificationResource(
	t *testing.T, p *Processor, request models.Chf_ConvCharging_ChargingDataRequest,
	callback string, usages ...models.Chf_ConvCharging_MultipleUnitUsage,
) notificationResource {
	t.Helper()
	request.NotifyUri = chargingNotificationBaseURL + callback
	consumer := *request.NfConsumerIdentification
	consumer.NFName = path.Base(callback)
	request.NfConsumerIdentification = &consumer
	response, location, problem := p.ChargingDataCreate(request, false)
	require.Nil(t, problem)
	require.NotNil(t, response)
	ref := path.Base(location)
	request.InvocationSequenceNumber++
	// An update may omit notifyUri; it must retain the URI from Create.
	request.NotifyUri = ""
	request.MultipleUnitUsage = usages
	response, problem = p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.NotNil(t, response)
	return notificationResource{ref: ref, request: request}
}

func notificationUsage(rg int32, upf string) models.Chf_ConvCharging_MultipleUnitUsage {
	usage := onlineQuotaUsage(upf, 0, true)
	usage.RatingGroup = rg
	return usage
}

func expectChargingNotification(callback string, rg int32, status int) {
	gock.New(chargingNotificationBaseURL).Post(callback).AddMatcher(
		func(request *http.Request, _ *gock.Request) (bool, error) {
			var body models.Chf_ConvCharging_ChargingNotifyRequest
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				return false, err
			}
			return body.NotificationType == models.Chf_ConvCharging_NotificationType_REAUTHORIZATION &&
				len(body.ReauthorizationDetails) == 1 && body.ReauthorizationDetails[0].RatingGroup == rg, nil
		}).Reply(status)
}

func requireChargingNotifications(t *testing.T) {
	t.Helper()
	require.True(t, gock.IsDone(), "each affected resource must receive its notification")
	require.False(t, gock.HasUnmatchedRequest(), "no duplicate or unrelated callback is allowed")
}

func TestChargingNotificationUsesResourceRatingGroups(t *testing.T) {
	for _, tc := range []struct {
		name      string
		otherRG   int32
		otherPath string
	}{
		{name: "distinct rating groups", otherRG: 20, otherPath: "/b"},
		{name: "shared rating group", otherRG: 10, otherPath: "/b"},
		{name: "shared callback still represents two resources", otherRG: 10, otherPath: "/a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, request := notificationProcessor(t)
			createNotificationResource(t, p, request, "/a",
				notificationUsage(10, "upf-a"), notificationUsage(10, "upf-b"))
			createNotificationResource(t, p, request, tc.otherPath, notificationUsage(tc.otherRG, "upf-c"))
			expectChargingNotification("/a", 10, http.StatusNoContent)
			if tc.otherRG == 10 {
				expectChargingNotification(tc.otherPath, 10, http.StatusNoContent)
			}
			p.NotifyRecharge(request.SubscriberIdentifier, 10)
			requireChargingNotifications(t)
			if tc.otherRG != 10 {
				expectChargingNotification(tc.otherPath, tc.otherRG, http.StatusNoContent)
				p.NotifyRecharge(request.SubscriberIdentifier, tc.otherRG)
				requireChargingNotifications(t)
			}
			p.NotifyRecharge(request.SubscriberIdentifier, 30)
			requireChargingNotifications(t)
		})
	}
}

func TestChargingNotificationUpdateAndPartialCDRKeepResourceURI(t *testing.T) {
	p, request := notificationProcessor(t)
	a := createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
	b := createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))
	a.request.InvocationSequenceNumber++
	a.request.NotifyUri = chargingNotificationBaseURL + "/a-new"
	a.request.Triggers = []models.Chf_ConvCharging_Trigger{{
		TriggerType:     models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT,
		TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
	}}
	_, problem := p.ChargingDataUpdate(a.request, a.ref)
	require.Nil(t, problem)
	previousUpdate := a.request
	ue, ok := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	require.True(t, ok)
	require.NotNil(t, ue.Cdr[a.ref].ChargingFunctionRecord.RecordSequenceNumber)
	require.Equal(t, int64(2), *ue.Cdr[a.ref].ChargingFunctionRecord.RecordSequenceNumber)
	expectChargingNotification("/a-new", 10, http.StatusNoContent)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)

	// Applying B's CDR and then an A update with no URI must preserve both callbacks.
	b.request.InvocationSequenceNumber++
	_, problem = p.ChargingDataUpdate(b.request, b.ref)
	require.Nil(t, problem)
	a.request.InvocationSequenceNumber++
	a.request.NotifyUri = ""
	a.request.Triggers = nil
	_, problem = p.ChargingDataUpdate(a.request, a.ref)
	require.Nil(t, problem)
	expectChargingNotification("/a-new", 10, http.StatusNoContent)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)

	// Replaying an older successful invocation must not roll back a newer URI.
	a.request.InvocationSequenceNumber++
	a.request.NotifyUri = chargingNotificationBaseURL + "/a-latest"
	_, problem = p.ChargingDataUpdate(a.request, a.ref)
	require.Nil(t, problem)
	_, problem = p.ChargingDataUpdate(previousUpdate, a.ref)
	require.Nil(t, problem)
	expectChargingNotification("/a-latest", 10, http.StatusNoContent)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationAllowsUpdateWhileCallbackIsBlocked(t *testing.T) {
	p, request := notificationProcessor(t)
	a := createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
	createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))
	ue, ok := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	require.True(t, ok)
	entered, resume, done := make(chan bool, 1), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	gock.New(chargingNotificationBaseURL).Post("/a").AddMatcher(
		func(*http.Request, *gock.Request) (bool, error) {
			unlocked := ue.CULock.TryLock()
			if unlocked {
				ue.CULock.Unlock()
			}
			entered <- unlocked
			<-resume
			return true, nil
		}).Reply(http.StatusNoContent)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	go func() {
		defer close(done)
		p.NotifyRecharge(request.SubscriberIdentifier, 10)
	}()
	t.Cleanup(func() {
		release()
		<-done
	})
	select {
	case unlocked := <-entered:
		require.True(t, unlocked, "callback I/O must not hold the UE lock")
	case <-done:
		t.Fatal("resource A did not receive its callback")
	}
	a.request.InvocationSequenceNumber++
	a.request.NotifyUri = chargingNotificationBaseURL + "/a-new"
	_, problem := p.ChargingDataUpdate(a.request, a.ref)
	require.Nil(t, problem)
	release()
	<-done
	requireChargingNotifications(t)
	expectChargingNotification("/a-new", 10, http.StatusNoContent)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationReleaseOnlyRetiresItsResource(t *testing.T) {
	for _, releaseFirst := range []bool{true, false} {
		name := "release later resource"
		if releaseFirst {
			name = "release earlier resource"
		}
		t.Run(name, func(t *testing.T) {
			p, request := notificationProcessor(t)
			a := createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
			b := createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))
			retired, remaining, callback := b, a, "/a"
			if releaseFirst {
				retired, remaining, callback = a, b, "/b"
			}
			retired.request.InvocationSequenceNumber++
			retired.request.MultipleUnitUsage[0].RequestedUnit = nil
			require.Nil(t, p.ChargingDataRelease(retired.request, retired.ref))
			expectChargingNotification(callback, 10, http.StatusNoContent)
			p.NotifyRecharge(request.SubscriberIdentifier, 10)
			requireChargingNotifications(t)

			// A rejected update on the retired ref cannot replace the surviving URI.
			retired.request.InvocationSequenceNumber++
			retired.request.NotifyUri = chargingNotificationBaseURL + "/retired"
			_, problem := p.ChargingDataUpdate(retired.request, retired.ref)
			require.NotNil(t, problem)
			require.Equal(t, int32(http.StatusNotFound), problem.Status)
			expectChargingNotification(callback, 10, http.StatusNoContent)
			p.NotifyRecharge(request.SubscriberIdentifier, 10)
			requireChargingNotifications(t)

			remaining.request.InvocationSequenceNumber++
			remaining.request.MultipleUnitUsage[0].RequestedUnit = nil
			require.Nil(t, p.ChargingDataRelease(remaining.request, remaining.ref))
			p.NotifyRecharge(request.SubscriberIdentifier, 10)
			requireChargingNotifications(t)
		})
	}
}

func TestChargingNotificationFailedCreateAndOneTimeEventKeepExistingURI(t *testing.T) {
	p, request := notificationProcessor(t)
	createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
	request.NotifyUri = chargingNotificationBaseURL + "/failed"
	consumer := *request.NfConsumerIdentification
	consumer.NFPLMNID = &models.PlmnId{Mcc: "invalid", Mnc: "01"}
	request.NfConsumerIdentification = &consumer
	response, _, problem := p.ChargingDataCreate(request, false)
	require.Nil(t, response)
	require.NotNil(t, problem)
	expectChargingNotification("/a", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)

	consumer.NFPLMNID = nil
	request.NotifyUri = chargingNotificationBaseURL + "/one-time"
	request.OneTimeEvent = true
	response, _, problem = p.ChargingDataCreate(request, false)
	require.Nil(t, problem)
	require.NotNil(t, response)
	expectChargingNotification("/a", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationFailedUpdateKeepsExistingURI(t *testing.T) {
	p, request := notificationProcessor(t)
	a := createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
	createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))
	a.request.InvocationSequenceNumber++
	a.request.NotifyUri = chargingNotificationBaseURL + "/failed"
	p.serviceUsage = func(*chf_context.ChfUe, *charging_datatype.ServiceUsageRequest) (
		*charging_datatype.ServiceUsageResponse, error,
	) {
		return nil, charging.ErrChargingDataNotFound
	}
	response, problem := p.ChargingDataUpdate(a.request, a.ref)
	require.Nil(t, response)
	require.NotNil(t, problem)
	require.Equal(t, "CHARGING_FAILED", problem.Cause)
	expectChargingNotification("/a", 10, http.StatusNoContent)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationDeliveryFailureDoesNotSuppressOtherResource(t *testing.T) {
	p, request := notificationProcessor(t)
	createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
	createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))
	expectChargingNotification("/a", 10, http.StatusServiceUnavailable)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationSkipsClosedResourceAwaitingCDRRetry(t *testing.T) {
	p, request := notificationProcessor(t)
	a := createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
	createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))
	a.request.InvocationSequenceNumber++
	a.request.MultipleUnitUsage = nil
	p.cdrWriter = func(string, []*cdrType.CHFRecord) error { return errors.New("CDR write failed") }
	require.NotNil(t, p.ChargingDataRelease(a.request, a.ref))
	ue, ok := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	require.True(t, ok)
	require.True(t, ue.CDRProgress[a.ref].Closed)
	expectChargingNotification("/b", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationReplacesURIOnlyAfterCDRRetrySucceeds(t *testing.T) {
	p, request := notificationProcessor(t)
	resource := createNotificationResource(t, p, request, "/original", notificationUsage(10, "upf-a"))
	resource.request.InvocationSequenceNumber++
	resource.request.NotifyUri = chargingNotificationBaseURL + "/replacement"

	writer := p.cdrWriter
	p.cdrWriter = func(string, []*cdrType.CHFRecord) error {
		return errors.New("temporary CDR write failure")
	}
	response, problem := p.ChargingDataUpdate(resource.request, resource.ref)
	require.Nil(t, response)
	require.NotNil(t, problem)
	require.EqualValues(t, http.StatusInternalServerError, problem.Status)

	expectChargingNotification("/original", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)

	p.cdrWriter = writer
	response, problem = p.ChargingDataUpdate(resource.request, resource.ref)
	require.Nil(t, problem)
	require.NotNil(t, response)

	expectChargingNotification("/replacement", 10, http.StatusNoContent)
	p.NotifyRecharge(request.SubscriberIdentifier, 10)
	requireChargingNotifications(t)
}

func TestChargingNotificationPendingResource(t *testing.T) {
	for _, action := range []string{"replace URI", "release", "final usage"} {
		t.Run(action, func(t *testing.T) {
			p, request := notificationProcessor(t)
			ue, ok := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
			require.True(t, ok)
			a := createNotificationResource(t, p, request, "/a", notificationUsage(10, "upf-a"))
			b := createNotificationResource(t, p, request, "/b", notificationUsage(10, "upf-b"))

			// Block whichever callback arrives first. Map iteration order is unspecified.
			entered := make(chan string, 1)
			resume, done := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			gock.New(chargingNotificationBaseURL).Post("/[ab]$").AddMatcher(
				func(r *http.Request, _ *gock.Request) (bool, error) {
					entered <- r.URL.Path
					<-resume
					return true, nil
				}).Reply(http.StatusNoContent)
			if action == "replace URI" {
				expectChargingNotification("/latest", 10, http.StatusNoContent)
			}
			go func() {
				defer close(done)
				p.NotifyRecharge(request.SubscriberIdentifier, 10)
			}()
			t.Cleanup(func() {
				unblock()
				<-done
			})
			pending := a
			select {
			case first := <-entered:
				if first == "/a" {
					pending = b
				}
			case <-done:
				t.Fatal("no callback received")
			}

			require.True(t, ue.CULock.TryLock(), "callback I/O must not hold the UE lock")
			ue.CULock.Unlock()
			pending.request.InvocationSequenceNumber++
			switch action {
			case "replace URI":
				pending.request.NotifyUri = chargingNotificationBaseURL + "/latest"
				_, problem := p.ChargingDataUpdate(pending.request, pending.ref)
				require.Nil(t, problem)
			case "release":
				pending.request.MultipleUnitUsage[0].RequestedUnit = nil
				require.Nil(t, p.ChargingDataRelease(pending.request, pending.ref))
			case "final usage":
				pending.request.MultipleUnitUsage[0].RequestedUnit = nil
				_, problem := p.ChargingDataUpdate(pending.request, pending.ref)
				require.Nil(t, problem)
			}
			unblock()
			<-done
			requireChargingNotifications(t)
		})
	}
}
