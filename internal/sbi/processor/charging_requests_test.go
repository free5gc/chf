package processor

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.uber.org/mock/gomock"
	"gopkg.in/yaml.v2"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	"github.com/free5gc/chf/cdr/cdrType"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/chf/internal/testutil"
	"github.com/free5gc/chf/pkg/app"
	"github.com/free5gc/chf/pkg/factory"
	"github.com/free5gc/openapi/models"
)

func TestChargingRequestReplaysResultAfterContextRemoval(t *testing.T) {
	for _, operation := range []string{chargingUpdateOperation, chargingReleaseOperation} {
		t.Run(operation, func(t *testing.T) {
			p, request, ref := chargingRequestSession(t)
			calls := countAccountCalls(p)
			first := chargingAPIResponse(t, p, request, ref, operation)
			status := http.StatusOK
			if operation == chargingReleaseOperation {
				status = http.StatusNoContent
			}
			require.Equal(t, status, first.Code, first.Body.String())
			chf_context.GetSelf().UePool.Delete(request.SubscriberIdentifier)
			// The same running processor retains the response after UE removal.
			request.RetransmissionIndicator = true
			replayed := chargingAPIResponse(t, p, request, ref, operation)
			require.Equal(t, status, replayed.Code)
			require.Equal(t, first.Body.String(), replayed.Body.String())
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

func TestChargingRequestRejectsChangedContentAndOperation(t *testing.T) {
	for _, change := range []string{"usage", "subscriber", "operation"} {
		t.Run(change, func(t *testing.T) {
			p, request, ref := chargingRequestSession(t)
			calls := countAccountCalls(p)
			_, problem := p.ChargingDataUpdate(request, ref)
			require.Nil(t, problem)
			if change == "usage" {
				request.MultipleUnitUsage[0].UsedUnitContainer[0].TotalVolume++
			}
			if change == "subscriber" {
				request.SubscriberIdentifier = "imsi-other"
			}
			if change == "operation" {
				problem = p.ChargingDataRelease(request, ref)
			} else {
				_, problem = p.ChargingDataUpdate(request, ref)
			}
			require.NotNil(t, problem)
			require.Equal(t, int32(http.StatusBadRequest), problem.Status)
			require.Equal(t, "MANDATORY_IE_INCORRECT", problem.Cause)
			require.Len(t, problem.InvalidParams, 1)
			require.Equal(t, "/invocationSequenceNumber", problem.InvalidParams[0].Param)
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

func TestChargingRequestInProgressBlocksConcurrentOperations(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	started, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	allow := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(func() { allow(); <-done })
	original := p.accountDebit
	var calls atomic.Int32
	p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
		*charging_datatype.AccountDebitResponse, error,
	) {
		calls.Add(1)
		close(started)
		<-proceed
		return original(ue, account)
	}
	go func() {
		defer close(done)
		_, problem := p.ChargingDataUpdate(request, ref)
		if problem != nil {
			t.Errorf("original request failed: %+v", problem)
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("update did not reach accounting")
	}
	_, problem := p.ChargingDataUpdate(request, ref)
	require.NotNil(t, problem)
	require.Equal(t, int32(http.StatusServiceUnavailable), problem.Status)
	require.Equal(t, "NF_CONGESTION", problem.Cause, "TS 32.291 5.2.2.4 step 2b: a 5xx carries a cause")
	request.InvocationSequenceNumber++
	require.NotNil(t, p.ChargingDataRelease(request, ref))
	require.Equal(t, int32(1), calls.Load())
	allow()
	<-done
}

func TestChargingRetryUsesOriginalSettlementAndWritesUsageOnce(t *testing.T) {
	for _, operation := range []string{chargingUpdateOperation, chargingReleaseOperation} {
		t.Run(operation, func(t *testing.T) {
			p, request, ref := chargingRequestSession(t)
			calls := countAccountCalls(p)
			writes := 0
			var written []*cdrType.CHFRecord
			p.cdrWriter = func(_ string, records []*cdrType.CHFRecord) error {
				written = records
				writes++
				if writes == 1 {
					return errors.New("CDR output unavailable")
				}
				return nil
			}
			first := chargingAPIResponse(t, p, request, ref, operation)
			require.Equal(t, http.StatusInternalServerError, first.Code)
			require.Contains(t, first.Body.String(), "SYSTEM_FAILURE")
			require.Equal(t, int32(1), calls.Load())
			// A new sequence cannot bypass the pending operation.
			next := request
			next.InvocationSequenceNumber++
			require.Equal(t, http.StatusServiceUnavailable, chargingAPIResponse(t, p, next, ref, operation).Code)
			// A retry uses the memory snapshot even if the rating service is unavailable.
			p.serviceUsage = func(
				*chf_context.ChfUe, *charging_datatype.ServiceUsageRequest,
			) (*charging_datatype.ServiceUsageResponse, error) {
				t.Fatal("retry must not repeat rating")
				return nil, nil
			}
			request.RetransmissionIndicator = true
			retried := chargingAPIResponse(t, p, request, ref, operation)
			status := http.StatusOK
			if operation == chargingReleaseOperation {
				status = http.StatusNoContent
			}
			require.Equal(t, status, retried.Code, retried.Body.String())
			require.Equal(t, int32(1), calls.Load())
			volume, entries := cdrUsageTotals(written)
			require.Equal(t, int64(40), volume)
			require.Equal(t, 1, entries)
		})
	}
}

func TestChargingNewProcessorDoesNotRestoreRemovedResource(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	require.Equal(t, http.StatusOK, chargingAPIResponse(t, p, request, ref, chargingUpdateOperation).Code)
	chf_context.GetSelf().UePool.Delete(request.SubscriberIdentifier)
	fresh := &Processor{}
	t.Cleanup(fresh.Stop)
	for _, operation := range []string{chargingUpdateOperation, chargingReleaseOperation} {
		request.InvocationSequenceNumber++
		require.Equal(t, http.StatusNotFound, chargingAPIResponse(t, fresh, request, ref, operation).Code)
	}
}

func TestMongoChargingRetryAfterLostAccountReplyDoesNotDebitTwice(t *testing.T) {
	for _, operation := range []string{chargingUpdateOperation, chargingReleaseOperation} {
		t.Run(operation, func(t *testing.T) {
			db := testutil.Mongo(t)
			p, request, ref := chargingRequestSession(t)
			p.serviceUsage = fixedQuotaRating(1)
			useMongoQuotaAccount(t, p, db, request.SubscriberIdentifier, "100")
			original := p.accountDebit
			calls := 0
			p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
				*charging_datatype.AccountDebitResponse, error,
			) {
				response, err := original(ue, account)
				if err != nil {
					return nil, err
				}
				calls++
				if calls == 1 {
					return nil, errors.New("account reply lost after debit")
				}
				return response, nil
			}
			failure := chargingAPIResponse(t, p, request, ref, operation)
			require.Equal(t, http.StatusInternalServerError, failure.Code)
			require.Contains(t, failure.Body.String(), "SYSTEM_FAILURE")
			requireQuotaBalance(t, db, request.SubscriberIdentifier, 60)
			request.RetransmissionIndicator = true
			status := http.StatusOK
			if operation == chargingReleaseOperation {
				status = http.StatusNoContent
			}
			reply := chargingAPIResponse(t, p, request, ref, operation)
			require.Equal(t, status, reply.Code, reply.Body.String())
			require.Equal(t, 2, calls)
			requireQuotaBalance(t, db, request.SubscriberIdentifier, 60)
		})
	}
}

func TestChargingRechargeWaitsForPendingInvocation(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	p.serviceUsage = fixedQuotaRating(1)
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 0, true)}
	grants := 0
	p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
		*charging_datatype.AccountDebitResponse, error,
	) {
		response, err := grantQuotaRequest(ue, account)
		grants++
		if grants == 1 {
			response.MultipleServicesCreditControl.GrantedServiceUnit.CCTotalOctets = 50
			response.MultipleServicesCreditControl.FinalUnitIndication = &charging_datatype.FinalUnitIndication{
				FinalUnitAction: charging_datatype.TERMINATE,
			}
		}
		return response, err
	}
	p.cdrWriter = func(string, []*cdrType.CHFRecord) error { return errors.New("CDR output unavailable") }
	_, problem := p.ChargingDataUpdate(request, ref)
	require.NotNil(t, problem)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	active, err := p.rechargeQuotas(ue, 10)
	require.NoError(t, err)
	require.True(t, active)
	p.cdrWriter = nil
	response, problem := p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Equal(t, uint64(50), response.MultipleUnitInformation[0].GrantedUnit.TotalVolume)
	require.Equal(t, 1, grants)
	request.InvocationSequenceNumber++
	request.MultipleUnitUsage[0].UsedUnitContainer[0].TotalVolume = 50
	response, problem = p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Equal(t, uint64(100), response.MultipleUnitInformation[0].GrantedUnit.TotalVolume)
	require.Equal(t, 2, grants)
}

func TestChargingReleaseCleansResourceAndPreservesOtherSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, request, ref := chargingRequestSession(t)
		ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
		calls := countAccountCalls(p)
		otherRef := ref + "-other"
		otherCDR, err := p.OpenCDR(request, ue, otherRef, false)
		require.NoError(t, err)
		ue.Cdr[otherRef] = otherCDR
		ue.Records = append(ue.Records, otherCDR)
		key := charging.QuotaKey{ChargingDataRef: ref, RatingGroup: 10, UPFID: "upf-a"}
		ue.PendingRecharges = map[charging.QuotaKey]bool{key: true}
		first := chargingAPIResponse(t, p, request, ref, chargingReleaseOperation)
		require.Equal(t, http.StatusNoContent, first.Code, first.Body.String())
		require.NotContains(t, ue.Cdr, ref)
		require.NotContains(t, ue.CDRProgress, ref)
		require.NotContains(t, ue.Quotas, key)
		require.NotContains(t, ue.PendingRecharges, key)
		require.Len(t, ue.Records, 1)
		require.Equal(t, otherCDR, ue.Records[0])
		_, exists := chf_context.GetSelf().ChfUeFindBySupi(ue.Supi)
		require.True(t, exists, "the other session still owns the UE")
		require.Nil(t, p.ChargingDataRelease(request, ref), "release response can still be replayed")
		require.Equal(t, int32(1), calls.Load())
		require.Nil(t, p.ChargingDataRelease(request, otherRef))
		_, exists = chf_context.GetSelf().ChfUeFindBySupi(ue.Supi)
		require.False(t, exists)
		require.Empty(t, ue.Cdr)
		require.Empty(t, ue.CDRProgress)
		require.Empty(t, ue.Records)
		// The short response cache expires. An old request must now return 404,
		// even if a new session for the same SUPI has already been created.
		time.Sleep(charging.ReplayWindow)
		synctest.Wait()
		chf_context.GetSelf().UePool.Store(ue.Supi, &chf_context.ChfUe{Supi: ue.Supi})
		problem := p.ChargingDataRelease(request, ref)
		require.NotNil(t, problem)
		require.Equal(t, int32(http.StatusNotFound), problem.Status)
		require.Equal(t, int32(2), calls.Load())
	})
}

func TestChargingExpiredResponseCannotDebitOldSequenceAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, request, ref := chargingRequestSession(t)
		calls := countAccountCalls(p)
		_, problem := p.ChargingDataUpdate(request, ref)
		require.Nil(t, problem)
		time.Sleep(charging.ReplayWindow)
		synctest.Wait()
		ue, exists := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
		require.True(t, exists, "response expiry must not retire a live session")
		require.Contains(t, ue.Cdr, ref)
		require.Equal(t, request.InvocationSequenceNumber, ue.CDRProgress[ref].Sequence)
		_, problem = p.ChargingDataUpdate(request, ref)
		require.NotNil(t, problem)
		require.Equal(t, int32(http.StatusBadRequest), problem.Status)
		require.Equal(t, "MANDATORY_IE_INCORRECT", problem.Cause)
		require.Len(t, problem.InvalidParams, 1)
		require.Equal(t, "/invocationSequenceNumber", problem.InvalidParams[0].Param)
		require.Equal(t, int32(1), calls.Load())
		request.InvocationSequenceNumber++
		_, problem = p.ChargingDataUpdate(request, ref)
		require.Nil(t, problem)
		require.Equal(t, int32(2), calls.Load(), "a new invocation can still charge")
	})
}

func TestChargingAbandonedUpdateRetiresResourceAndRejectsLateRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, request, ref := chargingRequestSession(t)
		calls := countAccountCalls(p)
		original := p.accountDebit
		p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
			*charging_datatype.AccountDebitResponse, error,
		) {
			_, err := original(ue, account)
			require.NoError(t, err)
			return nil, errors.New("account reply lost after debit")
		}
		_, problem := p.ChargingDataUpdate(request, ref)
		require.NotNil(t, problem)
		ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
		require.True(t, ue.CULock.TryLock(), "uncertain is a logical fence, not a held mutex")
		ue.CULock.Unlock()
		next := request
		next.InvocationSequenceNumber++
		require.NotNil(t, p.ChargingDataRelease(next, ref))
		time.Sleep(charging.UncertainTimeout)
		synctest.Wait()
		require.Empty(t, ue.Cdr)
		require.Empty(t, ue.CDRProgress)
		require.Empty(t, ue.Quotas)
		require.Empty(t, ue.Records)
		_, exists := chf_context.GetSelf().ChfUeFindBySupi(ue.Supi)
		require.False(t, exists)
		_, problem = p.ChargingDataUpdate(request, ref)
		require.NotNil(t, problem)
		require.Equal(t, int32(http.StatusNotFound), problem.Status)
		problem = p.ChargingDataRelease(next, ref)
		require.NotNil(t, problem)
		require.Equal(t, int32(http.StatusNotFound), problem.Status, "no unresolved-operation fence remains")
		require.Equal(t, int32(1), calls.Load(), "retirement never retries or refunds an ambiguous debit")
	})
}

// X1: the SMF retransmits the same invocation until its retry budget, which
// exceeds the CHF retention. A retransmission late in the window must still
// resume the invocation without a second debit; after retention it cannot.
func TestChargingRetryLateInRetentionResumesInvocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, request, ref := chargingRequestSession(t)
		calls := countAccountCalls(p)
		original := p.accountDebit
		lost := true
		p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
			*charging_datatype.AccountDebitResponse, error,
		) {
			response, err := original(ue, account)
			if lost {
				return nil, errors.New("account reply lost after debit")
			}
			return response, err
		}
		_, problem := p.ChargingDataUpdate(request, ref)
		require.NotNil(t, problem)
		require.Equal(t, int32(http.StatusInternalServerError), problem.Status)
		lost = false
		time.Sleep(50 * time.Second)
		synctest.Wait()
		request.RetransmissionIndicator = true
		_, problem = p.ChargingDataUpdate(request, ref)
		require.Nil(t, problem, "a same-seq retransmission within retention resumes")
		require.Equal(t, int32(2), calls.Load(), "the resumed step re-sends the same ABMF operation")
		next := request
		next.RetransmissionIndicator = false
		next.InvocationSequenceNumber++
		require.Nil(t, p.ChargingDataRelease(next, ref), "the fence is released after the resume")
	})
}

func TestChargingRetryRunningAtExpiryFinishesBeforeCleanup(t *testing.T) {
	for _, outcome := range []string{"success", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, request, ref := chargingRequestSession(t)
				started, proceed := make(chan struct{}), make(chan struct{})
				allow := sync.OnceFunc(func() { close(proceed) })
				defer allow()
				original := p.accountDebit
				attempts := 0
				p.accountDebit = func(ue *chf_context.ChfUe, account *charging_datatype.AccountDebitRequest) (
					*charging_datatype.AccountDebitResponse, error,
				) {
					attempts++
					if attempts == 1 {
						return nil, errors.New("account reply lost")
					}
					close(started)
					<-proceed
					if outcome == "failure" {
						return nil, errors.New("account reply still unknown")
					}
					return original(ue, account)
				}
				_, problem := p.ChargingDataUpdate(request, ref)
				require.NotNil(t, problem)
				done := make(chan *models.ProblemDetails, 1)
				go func() {
					_, retryProblem := p.ChargingDataUpdate(request, ref)
					done <- retryProblem
				}()
				<-started
				time.Sleep(charging.UncertainTimeout + time.Second)
				synctest.Wait()
				_, exists := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
				require.True(t, exists, "the timer must not remove a running retry's resource")
				allow()
				problem = <-done
				synctest.Wait()
				ue, exists := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
				if outcome == "success" {
					require.Nil(t, problem)
					require.True(t, exists)
					require.Contains(t, ue.Cdr, ref)
					// Let the old deadline pass again: a stopped callback cannot retire success.
					time.Sleep(charging.UncertainTimeout)
					synctest.Wait()
					_, exists = chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
					require.True(t, exists)
				} else {
					require.NotNil(t, problem)
					require.False(t, exists, "a failed retry past its original deadline must be cleaned up")
					_, problem = p.ChargingDataUpdate(request, ref)
					require.NotNil(t, problem)
					require.Equal(t, int32(http.StatusNotFound), problem.Status)
				}
			})
		})
	}
}

func TestChargingRetryRetentionConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        time.Duration
		invalid     bool
	}{
		{"default", "", charging.UncertainTimeout, false},
		{"configured", "90s", 90 * time.Second, false},
		{"negative", "-1s", 0, true},
		{"account replay boundary", "10m", 0, true},
		// yaml.v2 decodes a bare number into time.Duration as nanoseconds.
		{"unitless number", "60", 0, true},
		{"below lower bound", "9s", 0, true},
		{"lower bound", "10s", 10 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &factory.Config{Configuration: &factory.Configuration{}}
			if tc.value != "" {
				require.NoError(t, yaml.Unmarshal([]byte("configuration:\n  chargingRetryRetention: "+tc.value), cfg))
			}
			mockApp := app.NewMockApp(gomock.NewController(t))
			mockApp.EXPECT().Config().Return(cfg)
			p, err := NewProcessor(mockApp)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, p.requests.RetryRetention)
		})
	}
}

// TS 32.290 5.5.3: a final report ends the session even when an account is
// missing. CHARGING_FAILED is final: the CDR closes as an abnormal release and
// a retry replays the answer instead of debiting later.
func TestMongoChargingReleaseRejectsMissingAccount(t *testing.T) {
	db := testutil.Mongo(t)
	p, request, ref := chargingRequestSession(t)
	useMongoQuotaAccount(t, p, db, request.SubscriberIdentifier, "100")
	closed := captureClosedCDRs(p)
	collection := db.Collection("policyData.ues.chargingData")
	filter := bson.M{"ueId": request.SubscriberIdentifier, "ratingGroup": 10}
	removed, err := collection.DeleteOne(t.Context(), filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, removed.DeletedCount)

	response := chargingAPIResponse(t, p, request, ref, chargingReleaseOperation)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "CHARGING_FAILED")
	require.Contains(t, response.Body.String(), "rating groups [10]")
	require.Equal(t, []int64{cdrCauseAbnormalRelease}, *closed)
	_, live := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	require.False(t, live, "the released resource is retired")
	_, err = collection.InsertOne(t.Context(), bson.M{
		"ueId": request.SubscriberIdentifier, "ratingGroup": 10, "quota": "100",
	})
	require.NoError(t, err)

	request.RetransmissionIndicator = true
	retried := chargingAPIResponse(t, p, request, ref, chargingReleaseOperation)
	require.Equal(t, response.Code, retried.Code)
	require.Equal(t, response.Body.String(), retried.Body.String())
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 100)
}

// C1: CHARGING_FAILED without any accounting effect must release the
// invocation fence, so the consumer's next invocation is processed (not 503).
func TestChargingUpdateMissingDataReleasesInvocationFence(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	original := p.accountDebit
	missing := true
	p.accountDebit = func(ue *chf_context.ChfUe, r *charging_datatype.AccountDebitRequest) (
		*charging_datatype.AccountDebitResponse, error,
	) {
		if missing {
			return nil, charging.ErrChargingDataNotFound
		}
		return original(ue, r)
	}
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 0, true)}
	response := chargingAPIResponse(t, p, request, ref, chargingUpdateOperation)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "CHARGING_FAILED")

	missing = false
	request.InvocationSequenceNumber++
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 0, false)}
	released := chargingAPIResponse(t, p, request, ref, chargingReleaseOperation)
	require.Equal(t, http.StatusNoContent, released.Code, released.Body.String())
}

// X3: missing data does not appear by retrying. When another rating group was
// already debited, the Update settles it and reports the missing one per rating
// group (TS 32.291 resultCode), completing the invocation so the session is not
// fenced. The data is never restored here.
func TestChargingUpdateReportsMissingRatingGroupsAndCompletes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code models.Chf_ConvCharging_ResultCode
	}{
		{"account", charging.ErrAccountNotFound, models.Chf_ConvCharging_ResultCode_END_USER_SERVICE_DENIED},
		{"rating", charging.ErrChargingDataNotFound, models.Chf_ConvCharging_ResultCode_RATING_FAILED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, request, ref := chargingRequestSession(t)
			var debited []int32
			p.accountDebit = func(ue *chf_context.ChfUe, r *charging_datatype.AccountDebitRequest) (
				*charging_datatype.AccountDebitResponse, error,
			) {
				if tc.name == "account" && r.MultipleServicesCreditControl.RatingGroup == 20 {
					return nil, tc.err
				}
				debited = append(debited, int32(r.MultipleServicesCreditControl.RatingGroup))
				return grantQuotaRequest(ue, r)
			}
			rating := fixedQuotaRating(1)
			p.serviceUsage = func(ue *chf_context.ChfUe, r *charging_datatype.ServiceUsageRequest) (
				*charging_datatype.ServiceUsageResponse, error,
			) {
				if tc.name == "rating" && r.ServiceRating.ServiceIdentifier == 20 {
					return nil, tc.err
				}
				return rating(ue, r)
			}
			second := onlineQuotaUsage("upf-a", 0, true)
			second.RatingGroup = 20
			request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{
				onlineQuotaUsage("upf-a", 0, true), second,
			}
			response, problem := p.ChargingDataUpdate(request, ref)
			require.Nil(t, problem)
			require.Equal(t, []int32{10}, debited)
			require.Len(t, response.MultipleUnitInformation, 2)
			require.Equal(t, int32(10), response.MultipleUnitInformation[0].RatingGroup)
			require.Equal(t, uint64(100), response.MultipleUnitInformation[0].GrantedUnit.TotalVolume)
			require.Equal(t, int32(20), response.MultipleUnitInformation[1].RatingGroup)
			require.Equal(t, tc.code, response.MultipleUnitInformation[1].ResultCode)
			require.Nil(t, response.MultipleUnitInformation[1].GrantedUnit)

			// A retransmission replays the completed answer without debiting again.
			request.RetransmissionIndicator = true
			replayed, problem := p.ChargingDataUpdate(request, ref)
			require.Nil(t, problem)
			require.Equal(t, response.MultipleUnitInformation, replayed.MultipleUnitInformation)
			require.Equal(t, []int32{10}, debited)

			// The session is not fenced: the next invocation is processed.
			request.RetransmissionIndicator = false
			request.InvocationSequenceNumber++
			request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 100, false)}
			require.Nil(t, p.ChargingDataRelease(request, ref))
		})
	}
}

// A final report settles the entries that have data and reports the rest.
func TestChargingReleaseSettlesOtherRatingGroups(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	closed := captureClosedCDRs(p)
	var settled []int32
	p.accountDebit = func(ue *chf_context.ChfUe, r *charging_datatype.AccountDebitRequest) (
		*charging_datatype.AccountDebitResponse, error,
	) {
		if r.MultipleServicesCreditControl.RatingGroup == 20 {
			return nil, charging.ErrChargingDataNotFound
		}
		settled = append(settled, int32(r.MultipleServicesCreditControl.RatingGroup))
		return grantQuotaRequest(ue, r)
	}
	second := onlineQuotaUsage("upf-a", 5, false)
	second.RatingGroup = 20
	request.MultipleUnitUsage = append(request.MultipleUnitUsage, second)
	problem := p.ChargingDataRelease(request, ref)
	require.NotNil(t, problem)
	require.Equal(t, int32(http.StatusBadRequest), problem.Status)
	require.Equal(t, "CHARGING_FAILED", problem.Cause)
	require.Equal(t, []int32{10}, settled)
	require.Equal(t, []int64{cdrCauseAbnormalRelease}, *closed)
}

// C2: a congested backend refused the operation before any effect, so the
// answer is 503 NF_CONGESTION and the same invocation is processed again.
func TestChargingCongestionForgetsUnappliedInvocation(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	original := p.accountDebit
	var calls atomic.Int32
	p.accountDebit = func(ue *chf_context.ChfUe, r *charging_datatype.AccountDebitRequest) (
		*charging_datatype.AccountDebitResponse, error,
	) {
		if calls.Add(1) == 1 {
			return nil, charging.ErrCongested
		}
		return original(ue, r)
	}
	response := chargingAPIResponse(t, p, request, ref, chargingUpdateOperation)
	require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "NF_CONGESTION")
	request.RetransmissionIndicator = true
	response = chargingAPIResponse(t, p, request, ref, chargingUpdateOperation)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, int32(2), calls.Load())
}

func TestChargingReleaseRejectsMissingTariffWithoutDebit(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	calls := countAccountCalls(p)
	p.serviceUsage = func(
		*chf_context.ChfUe, *charging_datatype.ServiceUsageRequest,
	) (*charging_datatype.ServiceUsageResponse, error) {
		return nil, charging.ErrChargingDataNotFound
	}
	response := chargingAPIResponse(t, p, request, ref, chargingReleaseOperation)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "CHARGING_FAILED")
	require.Zero(t, calls.Load())
}

// M1: the SMF (requestFreshQuota) asks for credit after an abandoned Update
// with a zero-volume online used-unit container and a RequestedUnit. The CHF
// must grant quota for that shape; an entry without any online container is
// not under credit control and gets nothing.
func TestChargingCreditOnlyRequestAfterAbandonedUpdateIsGranted(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	p.accountDebit = grantQuotaRequest
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 40, true)}
	response, problem := p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Len(t, response.MultipleUnitInformation, 1)

	creditOnly := models.Chf_ConvCharging_MultipleUnitUsage{
		RatingGroup: 10, UPFID: "upf-a",
		UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{{
			QuotaManagementIndicator: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING,
		}},
		RequestedUnit: &models.Chf_ConvCharging_RequestedUnit{TotalVolume: 100, UplinkVolume: 100, DownlinkVolume: 100},
	}
	request.InvocationSequenceNumber++
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{creditOnly}
	response, problem = p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Len(t, response.MultipleUnitInformation, 1)
	require.NotNil(t, response.MultipleUnitInformation[0].GrantedUnit, "credit-only request got no quota")
	require.Equal(t, uint64(100), response.MultipleUnitInformation[0].GrantedUnit.TotalVolume)

	// The shape without a used-unit container is skipped by the CHF.
	creditOnly.UsedUnitContainer = nil
	request.InvocationSequenceNumber++
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{creditOnly}
	response, problem = p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.Empty(t, response.MultipleUnitInformation)
}

// TS 29.500 Table 5.2.7.2-1 NOTE 1: MANDATORY_IE_INCORRECT / MISSING carry
// invalidParams; TS 32.291 Table 6.1.7.3-1: an unknown subscriber is USER_UNKNOWN.
func TestChargingRequestErrorsFollowSBICauses(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	for _, tc := range []struct {
		name    string
		ref     string
		change  func(*models.Chf_ConvCharging_ChargingDataRequest)
		cause   string
		pointer string
	}{
		{"missing subscriber", ref, func(r *models.Chf_ConvCharging_ChargingDataRequest) {
			r.SubscriberIdentifier = ""
		}, "MANDATORY_IE_MISSING", "/subscriberIdentifier"},
		{"negative sequence", ref, func(r *models.Chf_ConvCharging_ChargingDataRequest) {
			r.InvocationSequenceNumber = -1
		}, "MANDATORY_IE_INCORRECT", "/invocationSequenceNumber"},
		{"inconsistent UPFID", ref, func(r *models.Chf_ConvCharging_ChargingDataRequest) {
			named := onlineQuotaUsage("upf-a", 1, false)
			unnamed := onlineQuotaUsage("", 1, false)
			r.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{named, unnamed}
		}, "MANDATORY_IE_INCORRECT", "/multipleUnitUsage/1/uPFID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request
			tc.change(&req)
			_, problem := p.ChargingDataUpdate(req, tc.ref)
			require.NotNil(t, problem)
			require.Equal(t, int32(http.StatusBadRequest), problem.Status)
			require.Equal(t, tc.cause, problem.Cause)
			require.Len(t, problem.InvalidParams, 1)
			require.Equal(t, tc.pointer, problem.InvalidParams[0].Param)
		})
	}

	unknown := request
	unknown.SubscriberIdentifier = "imsi-208930000009999"
	unknown.InvocationSequenceNumber++
	problem := p.ChargingDataRelease(unknown, ref)
	require.NotNil(t, problem)
	require.Equal(t, int32(http.StatusNotFound), problem.Status)
	require.Equal(t, "USER_UNKNOWN", problem.Cause)
}

func TestMongoUnnumberedSMFUpdates(t *testing.T) {
	db := testutil.Mongo(t)
	p, request, ref := chargingRequestSession(t)
	useMongoQuotaAccount(t, p, db, request.SubscriberIdentifier, "1000")
	start := time.Now().UTC()
	ue, ok := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	require.True(t, ok)
	ue.CDRProgress = map[string]charging.CDRProgress{ref: {LegacyTime: start}}
	request.InvocationSequenceNumber = 0
	stamp := start.Add(time.Millisecond)
	request.InvocationTimeStamp = &stamp
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 0, true)}
	first, problem := p.chargingDataUpdate(request, ref, true)
	require.Nil(t, problem)
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 900)
	retry := request
	retry.RetransmissionIndicator = true
	replay, problem := p.chargingDataUpdate(retry, ref, true)
	require.Nil(t, problem)
	firstJSON, err := json.Marshal(first)
	require.NoError(t, err)
	replayJSON, err := json.Marshal(replay)
	require.NoError(t, err)
	require.JSONEq(t, string(firstJSON), string(replayJSON))
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 900)

	later := stamp.Add(time.Millisecond)
	request.InvocationTimeStamp = &later
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 100, true)}
	retry = request
	retry.RetransmissionIndicator = true
	_, problem = p.chargingDataUpdate(retry, ref, true)
	require.NotNil(t, problem)
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 900)
	_, problem = p.chargingDataUpdate(request, ref, true)
	require.Nil(t, problem)
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 800)

	// Model eviction of both response bodies. Applied usage still has a resource watermark.
	p.requests.Retire(ref)
	request.InvocationTimeStamp = &stamp
	_, problem = p.chargingDataUpdate(request, ref, true)
	require.NotNil(t, problem)
	requireQuotaBalance(t, db, request.SubscriberIdentifier, 800)
}

func TestNumberedResourceRejectsUnnumberedUpdates(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	stamp := time.Now().UTC()
	request.InvocationTimeStamp = &stamp
	request.InvocationSequenceNumber = 0
	_, problem := p.chargingDataUpdate(request, ref, true)
	require.NotNil(t, problem)

	// Explicit zero is a valid numbered invocation; a different body cannot reuse it.
	_, problem = p.chargingDataUpdate(request, ref, false)
	require.Nil(t, problem)
	request.MultipleUnitUsage[0].UsedUnitContainer[0].TotalVolume++
	_, problem = p.chargingDataUpdate(request, ref, false)
	require.NotNil(t, problem)
}
