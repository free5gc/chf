package charging

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fiorix/go-diameter/diam"
	"github.com/fiorix/go-diameter/diam/datatype"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
)

// ErrChargingDataNotFound identifies a missing subscriber rating or balance record.
var ErrChargingDataNotFound = errors.New("charging data not found")

// ErrAccountNotFound is the balance-record case of ErrChargingDataNotFound.
var ErrAccountNotFound = fmt.Errorf("%w: no account", ErrChargingDataNotFound)

type account struct {
	ID    any    `bson:"_id"`
	Quota string `bson:"quota"`
}
type accountResult struct {
	fingerprint string
	body        []byte
	err         error
	expires     time.Time
	timer       *time.Timer
}

// Accounts serializes operations per subscriber rating group only. The global
// mutex guards in-memory maps and is never held during MongoDB I/O.
type Accounts struct {
	// ReplayWindow bounds both result retention and the accepted request age.
	// Zero uses AccountReplayWindow. Set before serving requests.
	ReplayWindow time.Duration
	// MaxResults bounds retained results. Zero uses MaxAccountResults.
	MaxResults int
	// OperationTimeout bounds MongoDB work after the account lock is held, and
	// separately how long a request waits for that lock. Zero uses 5s.
	OperationTimeout time.Duration

	mu       sync.Mutex
	closed   bool
	policies *mongo.Collection
	results  map[string]*accountResult
	locks    map[string]*accountLock
}

type accountLock struct {
	ch   chan struct{}
	refs int
}

func NewAccounts(db *mongo.Database) *Accounts {
	return &Accounts{policies: db.Collection("policyData.ues.chargingData"), results: make(map[string]*accountResult)}
}

func (a *Accounts) window() time.Duration {
	if a.ReplayWindow > 0 {
		return a.ReplayWindow
	}
	return AccountReplayWindow
}

func (a *Accounts) capacity() int {
	if a.MaxResults > 0 {
		return a.MaxResults
	}
	return MaxAccountResults
}

func (a *Accounts) timeout() time.Duration {
	if a.OperationTimeout > 0 {
		return a.OperationTimeout
	}
	return 5 * time.Second
}

// lock waits for the per-account lock. A timeout here is not definitive: an
// earlier attempt of the same operation may still hold the lock.
func (a *Accounts) lock(ctx context.Context, key string) (func(), error) {
	a.mu.Lock()
	if a.locks == nil {
		a.locks = make(map[string]*accountLock)
	}
	l := a.locks[key]
	if l == nil {
		l = &accountLock{ch: make(chan struct{}, 1)}
		a.locks[key] = l
	}
	l.refs++
	a.mu.Unlock()
	release := func() {
		a.mu.Lock()
		l.refs--
		if l.refs == 0 && a.locks[key] == l {
			delete(a.locks, key)
		}
		a.mu.Unlock()
	}
	wait, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	select {
	case l.ch <- struct{}{}:
		return func() { <-l.ch; release() }, nil
	case <-wait.Done():
		release()
		return nil, fmt.Errorf("account busy: %w", wait.Err())
	}
}

func accountIdentity(request *charging_datatype.AccountDebitRequest) (string, string, string, error) {
	if request == nil || request.SubscriptionId == nil || request.MultipleServicesCreditControl == nil ||
		request.SessionId == "" || request.OriginHost == "" {
		return "", "", "", fmt.Errorf("account request is missing its identity or units")
	}
	if request.SubscriptionId.SubscriptionIdType != charging_datatype.END_USER_IMSI {
		return "", "", "", fmt.Errorf("unsupported subscriber type")
	}
	subscriber := "imsi-" + string(request.SubscriptionId.SubscriptionIdData)
	key, err := Digest([]any{
		request.OriginHost, request.SessionId, request.CcRequestNumber,
		request.SubscriptionId, request.MultipleServicesCreditControl.RatingGroup,
	})
	if err != nil {
		return "", "", "", err
	}
	fingerprint, err := Digest([]any{
		request.RequestedAction, request.CcRequestType,
		request.MultipleServicesCreditControl,
	})
	return subscriber, key, fingerprint, err
}

func calculateAccountResponse(request *charging_datatype.AccountDebitRequest, quota int64) (
	*charging_datatype.AccountDebitResponse, int64, error,
) {
	mscc := request.MultipleServicesCreditControl
	var credit *charging_datatype.MultipleServicesCreditControl
	validUnits := func(units uint64) bool { return units <= math.MaxInt64 }
	switch request.RequestedAction {
	case charging_datatype.REFUND_ACCOUNT:
		if mscc.RequestedServiceUnit == nil || !validUnits(uint64(mscc.RequestedServiceUnit.CCTotalOctets)) {
			return nil, 0, fmt.Errorf("invalid refund units")
		}
		amount := int64(mscc.RequestedServiceUnit.CCTotalOctets)
		if quota > math.MaxInt64-amount {
			return nil, 0, fmt.Errorf("refund overflows balance")
		}
		quota += amount
	case charging_datatype.DIRECT_DEBITING:
		switch request.CcRequestType {
		case charging_datatype.INITIAL_REQUEST, charging_datatype.UPDATE_REQUEST:
			if mscc.RequestedServiceUnit == nil || !validUnits(uint64(mscc.RequestedServiceUnit.CCTotalOctets)) {
				return nil, 0, fmt.Errorf("invalid reservation units")
			}
			amount := int64(mscc.RequestedServiceUnit.CCTotalOctets)
			available := max(quota, 0)
			credit = &charging_datatype.MultipleServicesCreditControl{
				RatingGroup:        mscc.RatingGroup,
				GrantedServiceUnit: &charging_datatype.GrantedServiceUnit{},
			}
			if amount > available {
				amount = available
				credit.FinalUnitIndication = &charging_datatype.FinalUnitIndication{
					FinalUnitAction: charging_datatype.TERMINATE,
				}
			}
			credit.GrantedServiceUnit.CCTotalOctets = datatype.Unsigned64(amount)
			quota -= amount
		case charging_datatype.TERMINATION_REQUEST:
			if mscc.UsedServiceUnit == nil || !validUnits(uint64(mscc.UsedServiceUnit.CCTotalOctets)) {
				return nil, 0, fmt.Errorf("invalid consumed units")
			}
			amount := int64(mscc.UsedServiceUnit.CCTotalOctets)
			if quota < math.MinInt64+amount {
				return nil, 0, fmt.Errorf("debit overflows balance")
			}
			quota -= amount
		default:
			return nil, 0, fmt.Errorf("unsupported account request type")
		}
	default:
		return nil, 0, fmt.Errorf("unsupported account action")
	}
	return &charging_datatype.AccountDebitResponse{
		SessionId: request.SessionId, ResultCode: diam.Success,
		OriginHost: request.DestinationHost, OriginRealm: request.DestinationRealm,
		CcRequestType: request.CcRequestType, CcRequestNumber: request.CcRequestNumber,
		EventTimestamp: datatype.Time(time.Now().UTC()),
		RemainingBalance: &charging_datatype.RemainingBalance{
			UnitValue: &charging_datatype.UnitValue{ValueDigits: datatype.Integer64(quota), Exponent: 0},
		},
		MultipleServicesCreditControl: credit,
	}, quota, nil
}

// Apply reads the same balance Webconsole edits. The response cache exists only
// in this ABMF process; no replay history or account copy is stored in MongoDB.
// ctx only carries cancellation; Apply applies its own timeouts.
func (a *Accounts) Apply(
	ctx context.Context, request *charging_datatype.AccountDebitRequest,
) (*charging_datatype.AccountDebitResponse, error) {
	subscriber, id, fingerprint, err := accountIdentity(request)
	if err != nil {
		return nil, err
	}
	window := a.window()
	now := time.Now()
	// CHF freezes this ID before sending a debit. Its issue time cannot be
	// refreshed by a late retransmission with a different EventTimestamp.
	parts := strings.SplitN(string(request.SessionId), ";", 3)
	if len(parts) != 3 || parts[0] != "chf" || parts[2] == "" {
		return nil, ErrExpired
	}
	issued, issueTimeErr := strconv.ParseInt(parts[1], 10, 64)
	if issueTimeErr != nil {
		return nil, ErrExpired
	}
	stamp := time.Unix(issued, 0)
	if now.Sub(stamp) >= window || stamp.After(now.Add(time.Minute)) {
		return nil, ErrExpired
	}
	ratingGroup := request.MultipleServicesCreditControl.RatingGroup
	// Every operation with this ID targets the same document, so this lock also
	// serializes duplicate deliveries of one operation.
	unlock, err := a.lock(ctx, fmt.Sprintf("%s\x00%d", subscriber, ratingGroup))
	if err != nil {
		return nil, err
	}
	defer unlock()
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrStopped
	}
	// Check again after waiting for the lock, under the mutex the expiry timer
	// also takes: a result evicted during the wait must not allow a new debit.
	if !time.Now().Before(stamp.Add(window)) {
		a.mu.Unlock()
		return nil, ErrExpired
	}
	if previous, ok := a.results[id]; ok {
		a.mu.Unlock()
		if previous.fingerprint != fingerprint {
			return nil, ErrConflict
		}
		if previous.err != nil {
			return nil, previous.err
		}
		var response charging_datatype.AccountDebitResponse
		if err = DecodeSnapshot(previous.body, &response); err != nil {
			return nil, err
		}
		return &response, nil
	}
	if len(a.results) >= a.capacity() {
		a.mu.Unlock()
		// Refused before touching the account: definitive, so the CHF may
		// process the invocation again.
		return nil, fmt.Errorf("%w: %d account results retained", ErrCongested, a.capacity())
	}
	a.mu.Unlock()

	// The timeout starts only once this operation owns the account.
	opCtx, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	expires := stamp.Add(window)
	filter := bson.M{"ueId": subscriber, "ratingGroup": ratingGroup}
	for attempt := 0; attempt < 32; attempt++ {
		var balance account
		if err = a.policies.FindOne(opCtx, filter).Decode(&balance); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				return nil, fmt.Errorf("%w for subscriber %s rating group %d",
					ErrAccountNotFound, subscriber, ratingGroup)
			}
			return nil, err
		}
		quota, parseErr := strconv.ParseInt(balance.Quota, 10, 64)
		if parseErr != nil {
			return nil, parseErr
		}
		response, remaining, calculateErr := calculateAccountResponse(request, quota)
		if calculateErr != nil {
			return nil, calculateErr
		}
		body, encodeErr := EncodeSnapshot(response)
		if encodeErr != nil {
			return nil, encodeErr
		}
		// Do not overwrite a concurrent Webconsole adjustment with a stale balance.
		result, updateErr := a.policies.UpdateOne(opCtx, bson.M{"_id": balance.ID, "quota": balance.Quota},
			bson.M{"$set": bson.M{"quota": strconv.FormatInt(remaining, 10)}})
		if updateErr != nil {
			// A lost database reply does not prove the debit failed. Keep this operation
			// blocked in memory instead of issuing a second debit with the same identity.
			unknown := fmt.Errorf("account write outcome unknown: %w", updateErr)
			a.mu.Lock()
			a.cacheResult(id, &accountResult{fingerprint: fingerprint, expires: expires, err: unknown})
			a.mu.Unlock()
			return nil, unknown
		}
		if result.MatchedCount == 1 {
			a.mu.Lock()
			a.cacheResult(id, &accountResult{fingerprint: fingerprint, body: body, expires: expires})
			a.mu.Unlock()
			return response, nil
		}
	}
	return nil, fmt.Errorf("account balance changed too often; retry the same operation")
}

// cacheResult is called with mu held. Replays keep the original issue-time deadline.
func (a *Accounts) cacheResult(id string, result *accountResult) {
	if a.closed {
		return
	}
	if previous := a.results[id]; previous != nil && previous.timer != nil {
		previous.timer.Stop()
	}
	a.results[id] = result
	result.timer = time.AfterFunc(time.Until(result.expires), func() { a.expire(id, result) })
}

func (a *Accounts) expire(id string, expected *accountResult) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A callback already dispatched before cancellation must not remove a replacement.
	if !a.closed && a.results[id] == expected {
		delete(a.results, id)
	}
}

// Stop cancels cached-result timers and prevents further account operations.
func (a *Accounts) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	for _, result := range a.results {
		if result.timer != nil {
			result.timer.Stop()
		}
	}
	a.results = nil
}
