package rf

import (
	"bytes"
	"math"
	"testing"

	"github.com/fiorix/go-diameter/diam"
	"github.com/fiorix/go-diameter/diam/datatype"
	"github.com/fiorix/go-diameter/diam/dict"
	"github.com/stretchr/testify/require"

	charging_code "github.com/free5gc/chf/ccs_diameter/code"
	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	charging_dict "github.com/free5gc/chf/ccs_diameter/dict"
	"github.com/free5gc/chf/internal/charging"
)

func TestRateServiceUsage(t *testing.T) {
	for _, tc := range []struct {
		stored         string
		consumed       uint32
		debitPrice     uint32
		quota, allowed uint32
		reservedPrice  uint32
	}{
		{"1", 100, 100, 100, 100, 100},
		{"3", 100, 300, 100, 33, 99},
		{"0.05", 100, 5, 5, 100, 5},
		{"0.05", 101, 6, 1, 20, 1},
		{"1.50", 3, 5, 5, 3, 5},
		{"0.0000000001", 1, 1, 100, math.MaxUint32, 1},
	} {
		tariff, err := buildTariff(tc.stored)
		require.NoError(t, err)
		debit, err := rateServiceUsage(&charging_datatype.ServiceRating{
			RequestSubType: charging_datatype.REQ_SUBTYPE_DEBIT, ConsumedUnits: datatype.Unsigned32(tc.consumed),
		}, tariff)
		require.NoError(t, err)
		require.Equal(t, datatype.Unsigned32(tc.debitPrice), debit.Price, tc.stored)
		require.Zero(t, debit.AllowedUnits)

		reserve, err := rateServiceUsage(&charging_datatype.ServiceRating{
			RequestSubType: charging_datatype.REQ_SUBTYPE_RESERVE, MonetaryQuota: datatype.Unsigned32(tc.quota),
		}, tariff)
		require.NoError(t, err)
		require.Equal(t, datatype.Unsigned32(tc.allowed), reserve.AllowedUnits, tc.stored)
		require.Equal(t, datatype.Unsigned32(tc.reservedPrice), reserve.Price, tc.stored)
	}
}

// A reservation at a zero unit cost has no number of allowed units and used
// to divide by zero, also for the zero quota the CHF reads the cost with.
func TestRateServiceUsageAtZeroUnitCost(t *testing.T) {
	tariff, err := buildTariff("0")
	require.NoError(t, err)
	_, err = rateServiceUsage(&charging_datatype.ServiceRating{
		RequestSubType: charging_datatype.REQ_SUBTYPE_RESERVE,
	}, tariff)
	require.Error(t, err)
	debit, err := rateServiceUsage(&charging_datatype.ServiceRating{
		RequestSubType: charging_datatype.REQ_SUBTYPE_DEBIT, ConsumedUnits: 100,
	}, tariff)
	require.NoError(t, err)
	require.Zero(t, debit.Price)
}

// The CHF reads back from the encoded answer the cost the tariff was stored
// with: a negative Exponent and a Scale-Factor of one survive the AVPs.
func TestTariffSurvivesTheServiceUsageAnswer(t *testing.T) {
	require.NoError(t, dict.Default.Load(bytes.NewReader([]byte(charging_dict.RateDictionary))))
	tariff, err := buildTariff("0.015")
	require.NoError(t, err)
	message := diam.NewRequest(charging_code.ServiceUsageMessage, charging_code.Re_interface, dict.Default)
	answer := message.Answer(diam.Success)
	require.NoError(t, answer.Marshal(&charging_datatype.ServiceUsageResponse{
		SessionId: "1", ResultCode: diam.Success,
		ServiceRating: &charging_datatype.ServiceRating{MonetaryTariff: tariff},
	}))
	wire, err := answer.Serialize()
	require.NoError(t, err)
	received, err := diam.ReadMessage(bytes.NewReader(wire), dict.Default)
	require.NoError(t, err)
	var response charging_datatype.ServiceUsageResponse
	require.NoError(t, received.Unmarshal(&response))

	require.Equal(t, datatype.Integer32(-3), response.ServiceRating.MonetaryTariff.RateElement.UnitCost.Exponent)
	require.Equal(t, datatype.Integer64(1), response.ServiceRating.MonetaryTariff.ScaleFactor.ValueDigits)
	cost, err := charging.TariffUnitCost(response.ServiceRating.MonetaryTariff)
	require.NoError(t, err)
	require.Equal(t, charging.UnitCost{Digits: 15, Decimals: 3}, cost)
}
