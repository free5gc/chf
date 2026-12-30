package processor

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/openapi/models"
)

var unitCostTestKey = charging.QuotaKey{ChargingDataRef: volumeTestRef, RatingGroup: volumeTestRG}

func requested(volume uint64) *models.Chf_ConvCharging_RequestedUnit {
	return &models.Chf_ConvCharging_RequestedUnit{TotalVolume: volume}
}

func TestFractionalUnitCostIsReservedAndDebited(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tariff    *charging_datatype.MonetaryTariff
		reserved  int64
		remaining int64
	}{
		// 1000 units requested, 600 of them used.
		{"1.50", testTariff(150, -2), 1500, 10_000 - 900},
		{"0.999", testTariff(999, -3), 999, 10_000 - 600},
		{"0.001", testTariff(1, -3), 1, 10_000 - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ue := setupVolumeTest(t, 1, 10_000)
			f.tariff = tc.tariff

			info, err := f.reserve(onlineUsage(0, requested(1000)))
			require.NoError(t, err)
			require.Equal(t, uint64(1000), info[0].GrantedUnit.TotalVolume)
			require.Equal(t, tc.reserved, ue.Quotas[unitCostTestKey].Reserved)
			require.Equal(t, 10_000-tc.reserved, f.balance)

			_, err = f.reserve(onlineUsage(600, nil))
			require.NoError(t, err)
			require.Equal(t, tc.remaining, f.balance)
		})
	}
}

func TestScaleFactorAppliesToTheCharge(t *testing.T) {
	for _, tc := range []struct {
		name      string
		scale     *charging_datatype.ScaleFactor
		remaining int64
	}{
		{"absent", nil, 10_000 - 1500},
		{"one", &charging_datatype.ScaleFactor{ValueDigits: 1}, 10_000 - 1500},
		{"two", &charging_datatype.ScaleFactor{ValueDigits: 2}, 10_000 - 3000},
		{"0.1", &charging_datatype.ScaleFactor{ValueDigits: 1, Exponent: -1}, 10_000 - 150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ue := setupVolumeTest(t, 1, 10_000)
			f.tariff = testTariff(15, -1)
			f.tariff.ScaleFactor = tc.scale

			_, err := f.reserve(onlineUsage(0, requested(1000)))
			require.NoError(t, err)
			require.Equal(t, tc.remaining, f.balance)
			require.Equal(t, 10_000-tc.remaining, ue.Quotas[unitCostTestKey].Reserved)

			_, err = f.reserve(onlineUsage(1000, nil))
			require.NoError(t, err)
			require.Equal(t, tc.remaining, f.balance)
		})
	}
}

// 100 reports of 5 units at 0.01 are 5 monetary units, not one per report.
func TestRoundingDoesNotAddUpOverReports(t *testing.T) {
	f, ue := setupVolumeTest(t, 1, 10_000)
	f.tariff = testTariff(1, -2)

	_, err := f.reserve(onlineUsage(0, requested(100)))
	require.NoError(t, err)
	for range 100 {
		_, err = f.reserve(onlineUsage(5, requested(100)))
		require.NoError(t, err)
	}
	require.Equal(t, int64(10_000-5), f.balance+ue.Quotas[unitCostTestKey].Reserved)
}

// At 1.5 the 150 reserved units leave 1 after 99 used units, which pays for
// no unit. It is topped up instead of granting zero volume.
func TestReservationBelowOneUnitIsToppedUp(t *testing.T) {
	f, ue := setupVolumeTest(t, 1, 10_000)
	f.tariff = testTariff(15, -1)

	_, err := f.reserve(onlineUsage(0, requested(100)))
	require.NoError(t, err)
	info, err := f.reserve(onlineUsage(99, requested(100)))
	require.NoError(t, err)

	require.Equal(t, uint64(100), info[0].GrantedUnit.TotalVolume)
	require.Equal(t, int64(150), ue.Quotas[unitCostTestKey].Reserved)
	require.Equal(t, int64(10_000-149-150), f.balance)
}

// 10 GiB at 0.001 would cost 10 737 419, but one grant holds at most
// Unsigned32 units. Reserving the full price would exceed the balance and
// turn an affordable grant into the final one.
func TestReservationMatchesTheLargestGrant(t *testing.T) {
	f, ue := setupVolumeTest(t, 1, 5_000_000)
	f.tariff = testTariff(1, -3)

	info, err := f.reserve(onlineUsage(0, requested(10*gib)))
	require.NoError(t, err)
	require.Equal(t, uint64(math.MaxUint32), info[0].GrantedUnit.TotalVolume)
	require.Equal(t, int64(4_294_968), ue.Quotas[unitCostTestKey].Reserved)
}

// A debit split over rating requests is rounded once, not once per request:
// 100 GB at 10^-10 are 10 monetary units in 24 requests.
func TestLastUsageAtAFractionalCostIsRoundedOnce(t *testing.T) {
	f, _ := setupVolumeTest(t, 1, 10_000)
	f.tariff = testTariff(1, -10)

	_, err := f.reserve(onlineUsage(100_000_000_000, nil))
	require.NoError(t, err)

	require.Len(t, f.consumedUnits, 1+24)
	require.Equal(t, int64(10_000-10), f.balance)
}

// The final report also uses what earlier reports overpaid.
func TestLastUsageUsesTheOverpaidRest(t *testing.T) {
	f, _ := setupVolumeTest(t, 1, 10_000)
	f.tariff = testTariff(1, -2)

	_, err := f.reserve(onlineUsage(0, requested(100)))
	require.NoError(t, err)
	_, err = f.reserve(onlineUsage(50, requested(100)))
	require.NoError(t, err)
	_, err = f.reserve(onlineUsage(50, nil))
	require.NoError(t, err)
	require.Equal(t, int64(10_000-1), f.balance)
}

// What a final report overpaid is used when the session requests quota again.
func TestOverpaidRestOutlivesAFinalReport(t *testing.T) {
	f, _ := setupVolumeTest(t, 1, 10_000)
	f.tariff = testTariff(1, -2)

	for range 2 {
		_, err := f.reserve(onlineUsage(0, requested(100)))
		require.NoError(t, err)
		_, err = f.reserve(onlineUsage(50, nil))
		require.NoError(t, err)
	}
	require.Equal(t, int64(10_000-1), f.balance)
}

// An external rating function may round Price down; its price is kept.
func TestPriceOfTheRatingFunctionIsKept(t *testing.T) {
	f, _ := setupVolumeTest(t, 1, 10_000)
	f.tariff = testTariff(15, -1)
	p := &Processor{accountDebit: f.debit}
	p.serviceUsage = func(ue *chf_context.ChfUe, sur *charging_datatype.ServiceUsageRequest) (
		*charging_datatype.ServiceUsageResponse, error,
	) {
		response, err := f.rate(ue, sur)
		if response.ServiceRating.Price > 0 {
			response.ServiceRating.Price = 4
		}
		return response, err
	}
	_, _, err := p.sessionChargingReservation(onlineUsage(3, nil), volumeTestRef, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(10_000-4), f.balance)
}

func TestUnusableTariffIsNotDebited(t *testing.T) {
	for name, tariff := range map[string]*charging_datatype.MonetaryTariff{
		"negative":              testTariff(-1, 0),
		"cost above Unsigned32": testTariff(1, 10),
		"too many decimals":     testTariff(1, -19),
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := setupVolumeTest(t, 1, 10_000)
			p := &Processor{accountDebit: f.debit}
			p.serviceUsage = func(*chf_context.ChfUe, *charging_datatype.ServiceUsageRequest) (
				*charging_datatype.ServiceUsageResponse, error,
			) {
				return &charging_datatype.ServiceUsageResponse{
					ServiceRating: &charging_datatype.ServiceRating{MonetaryTariff: tariff, AllowedUnits: 100},
				}, nil
			}

			_, _, err := p.sessionChargingReservation(onlineUsage(0, requested(100)), volumeTestRef, nil, nil)
			require.Error(t, err)
			require.Empty(t, f.debits)
		})
	}
}
