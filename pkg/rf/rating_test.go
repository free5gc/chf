package rf

import (
	"testing"

	"github.com/fiorix/go-diameter/diam/datatype"
	"github.com/stretchr/testify/require"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
)

func TestRateServiceUsageAtZeroUnitCost(t *testing.T) {
	// The CHF reads the unit cost with a reservation of zero, so a zero cost
	// must not reach the division even for a zero quota.
	for _, quota := range []datatype.Unsigned32{0, 100} {
		_, _, ok := rateServiceUsage(&charging_datatype.ServiceRating{
			RequestSubType: charging_datatype.REQ_SUBTYPE_RESERVE, MonetaryQuota: quota,
		}, 0)
		require.False(t, ok)
	}

	// A debit at zero cost is free.
	allowed, price, ok := rateServiceUsage(&charging_datatype.ServiceRating{
		RequestSubType: charging_datatype.REQ_SUBTYPE_DEBIT, ConsumedUnits: 100,
	}, 0)
	require.True(t, ok)
	require.Zero(t, allowed)
	require.Zero(t, price)

	allowed, price, ok = rateServiceUsage(&charging_datatype.ServiceRating{
		RequestSubType: charging_datatype.REQ_SUBTYPE_RESERVE, MonetaryQuota: 100,
	}, 3)
	require.True(t, ok)
	require.Equal(t, datatype.Unsigned32(33), allowed)
	require.Equal(t, datatype.Unsigned32(99), price)
}

func TestStoredUnitCostsThatCannotPriceAReservation(t *testing.T) {
	for _, stored := range []string{"0", "0.0", "abc", " 1", "4294967296"} {
		t.Run(stored, func(t *testing.T) {
			unitCost := tariffUnitCost(buildTaffif(stored))
			require.Zero(t, unitCost)
			_, _, ok := rateServiceUsage(&charging_datatype.ServiceRating{
				RequestSubType: charging_datatype.REQ_SUBTYPE_RESERVE,
			}, unitCost)
			require.False(t, ok)
		})
	}
}

func TestRateServiceUsageUnknownSubType(t *testing.T) {
	allowed, price, ok := rateServiceUsage(&charging_datatype.ServiceRating{RequestSubType: 99}, 0)
	require.True(t, ok)
	require.Zero(t, allowed)
	require.Zero(t, price)
}
