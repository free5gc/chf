// Copyright 2013-2015 go-diameter authors.  All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Diameter server example. This is by no means a complete server.
//
// If you'd like to test diameter over SSL, generate SSL certificates:
//   go run $GOROOT/src/crypto/tls/generate_cert.go --host localhost
//
// And start the server with `-cert_file cert.pem -key_file key.pem`.
//
// By default this server runs in a single OS thread. If you want to
// make it run on more, set the GOMAXPROCS=n environment variable.
// See Go's FAQ for details: http://golang.org/doc/faq#Why_no_multi_CPU

package rf

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"math"
	_ "net/http/pprof"
	"strconv"
	"sync"
	"time"

	"github.com/fiorix/go-diameter/diam"
	"github.com/fiorix/go-diameter/diam/datatype"
	"github.com/fiorix/go-diameter/diam/dict"
	"github.com/fiorix/go-diameter/diam/sm"
	"go.mongodb.org/mongo-driver/bson"

	charging_code "github.com/free5gc/chf/ccs_diameter/code"
	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	charging_dict "github.com/free5gc/chf/ccs_diameter/dict"
	"github.com/free5gc/chf/internal/charging"
	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/chf/pkg/factory"
	"github.com/free5gc/util/mongoapi"
)

const chargingDatasColl = "policyData.ues.chargingData"

func OpenServer(ctx context.Context, wg *sync.WaitGroup) {
	// Load our custom dictionary on top of the default one, which
	// always have the Base Protocol (RFC6733) and Credit Control
	// Application (RFC4006).
	mongodb := factory.ChfConfig.Configuration.Mongodb
	// Connect to MongoDB
	if err := mongoapi.SetMongoDB(mongodb.Name, mongodb.Url); err != nil {
		logger.InitLog.Errorf("InitpcfContext err: %+v", err)
		return
	}

	err := dict.Default.Load(bytes.NewReader([]byte(charging_dict.RateDictionary)))
	if err != nil {
		logger.RatingLog.Error(err)
	}
	settings := &sm.Settings{
		OriginHost:       datatype.DiameterIdentity("server"),
		OriginRealm:      datatype.DiameterIdentity("go-diameter"),
		VendorID:         13,
		ProductName:      "go-diameter",
		FirmwareRevision: 1,
	}

	// Create the state machine (mux) and set its message handlers.
	mux := sm.New(settings)
	mux.Handle("SUR", handleSUR())
	mux.HandleFunc("ALL", handleALL) // Catch all.

	// Print error reports.
	go printErrors(mux.ErrorReports())
	go func() {
		defer func() {
			logger.CgfLog.Infoln("Rating Function server stopped")
			wg.Done()
		}()
		<-ctx.Done()
	}()
	rfDiameter := factory.ChfConfig.Configuration.RfDiameter
	addr := rfDiameter.HostIPv4 + ":" + strconv.Itoa(rfDiameter.Port)
	go func() {
		errListen := diam.ListenAndServeTLS(addr, rfDiameter.Tls.Pem, rfDiameter.Tls.Key, mux, nil)
		if err != nil {
			log.Fatal(errListen)
		}
	}()
}

func printErrors(ec <-chan *diam.ErrorReport) {
	for err := range ec {
		logger.RatingLog.Errorf("Diam Error Report: %v", err)
	}
}

// Commenting the unused function
// func listen(addr, cert, key string, handler diam.Handler) error {
// 	// Start listening for connections.
// 	if len(cert) > 0 && len(key) > 0 {
// 		logger.RatingLog.Infof("Starting secure diameter server on %s", addr)
// 		return diam.ListenAndServeTLS(addr, cert, key, handler, nil)
// 	}

// 	logger.RatingLog.Infof("Starting diameter server on %s", addr)
// 	return diam.ListenAndServe(addr, handler, nil)
// }

// buildTariff returns the tariff of a stored unitCost, in monetary units per
// service unit. The tariff is not scaled, which is a Scale-Factor of one.
func buildTariff(unitCostStr string) (*charging_datatype.MonetaryTariff, error) {
	unitCost, err := charging.ParseUnitCost(unitCostStr)
	if err != nil {
		return nil, err
	}
	return &charging_datatype.MonetaryTariff{
		CurrencyCode: datatype.Unsigned32(901),
		ScaleFactor:  &charging_datatype.ScaleFactor{ValueDigits: 1},
		RateElement: &charging_datatype.RateElement{
			CCUnitType: charging_datatype.MONEY,
			UnitCost:   unitCost,
		},
	}, nil
}

// rateServiceUsage prices sr with tariff.
func rateServiceUsage(
	sr *charging_datatype.ServiceRating, tariff *charging_datatype.MonetaryTariff,
) (*charging_datatype.ServiceRating, error) {
	unitCost, err := charging.TariffUnitCost(tariff)
	if err != nil {
		return nil, err
	}
	rating := &charging_datatype.ServiceRating{MonetaryTariff: tariff}
	switch sr.RequestSubType {
	// price for the consumed units
	case charging_datatype.REQ_SUBTYPE_DEBIT:
		// TS 32.296 types Price as Unsigned32. The CHF splits a debit so
		// that its price fits; a price that still does not is capped.
		rating.Price = datatype.Unsigned32(min(unitCost.Amount(uint64(sr.ConsumedUnits)), math.MaxUint32))
	// price for the reserved units
	case charging_datatype.REQ_SUBTYPE_RESERVE:
		if unitCost.IsZero() {
			return nil, fmt.Errorf("a zero unit cost cannot price a reservation")
		}
		allowed := min(unitCost.Units(uint64(sr.MonetaryQuota)), math.MaxUint32)
		rating.AllowedUnits = datatype.Unsigned32(allowed)
		rating.Price = datatype.Unsigned32(unitCost.Amount(allowed))
	default:
		logger.RatingLog.Warnf("Unknow request type")
	}
	return rating, nil
}

func handleSUR() diam.HandlerFunc {
	return func(c diam.Conn, m *diam.Message) {
		var sur charging_datatype.ServiceUsageRequest
		var subscriberId string

		if err := m.Unmarshal(&sur); err != nil {
			logger.RatingLog.Errorf("Failed to parse message from %s: %s\n%s",
				c.RemoteAddr(), err, m)
			return
		}

		sr := sur.ServiceRating
		rg := uint32(sr.ServiceIdentifier)

		switch sur.SubscriptionId.SubscriptionIdType {
		case charging_datatype.END_USER_IMSI:
			subscriberId = "imsi-" + string(sur.SubscriptionId.SubscriptionIdData)
		}
		// // Retrieve tarrif information from database

		filter := bson.M{"ueId": subscriberId, "ratingGroup": rg}
		sua := charging_datatype.ServiceUsageResponse{
			SessionId: sur.SessionId, EventTimestamp: datatype.Time(time.Now()),
		}
		chargingInterface, err := mongoapi.RestfulAPIGetOne(chargingDatasColl, filter)
		if err != nil {
			logger.ChargingdataPostLog.Errorf("Get tariff error: %+v", err)
			sendServiceUsageAnswer(c, m, diam.UnableToComply, &sua)
			return
		}
		unitCostStr, ok := chargingInterface["unitCost"].(string)
		if !ok || unitCostStr == "" {
			logger.ChargingdataPostLog.Warnf("Missing tariff for UE %s rating group %d", subscriberId, rg)
			sendServiceUsageAnswer(c, m, charging_code.DiameterUserUnknown, &sua)
			return
		}
		monetaryTariff, err := buildTariff(unitCostStr)
		if err == nil {
			sua.ServiceRating, err = rateServiceUsage(sr, monetaryTariff)
		}
		if err != nil {
			// A tariff that cannot rate is answered like a missing one.
			logger.ChargingdataPostLog.Warnf("Unusable tariff for UE %s rating group %d: %v", subscriberId, rg, err)
			sendServiceUsageAnswer(c, m, charging_code.DiameterUserUnknown, &sua)
			return
		}

		sendServiceUsageAnswer(c, m, diam.Success, &sua)
	}
}

func sendServiceUsageAnswer(
	c diam.Conn, m *diam.Message, result uint32, response *charging_datatype.ServiceUsageResponse,
) {
	response.ResultCode = datatype.Unsigned32(result)
	answer := m.Answer(result)
	if err := answer.Marshal(response); err != nil {
		logger.RatingLog.Errorf("Marshal SUA: %v", err)
		return
	}
	if _, err := answer.WriteTo(c); err != nil {
		logger.RatingLog.Errorf("Write SUA to %s: %v", c.RemoteAddr(), err)
	}
}

func handleALL(c diam.Conn, m *diam.Message) {
	logger.RatingLog.Warnf("Received unexpected message from %s:\n%s", c.RemoteAddr(), m)
}
