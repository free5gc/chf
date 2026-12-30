package charging

import (
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/fiorix/go-diameter/diam/datatype"
	"github.com/stretchr/testify/require"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
)

func tariffOf(digits int64, exponent int32, scale *charging_datatype.ScaleFactor) *charging_datatype.MonetaryTariff {
	return &charging_datatype.MonetaryTariff{ScaleFactor: scale, RateElement: &charging_datatype.RateElement{
		UnitCost: &charging_datatype.UnitCost{
			ValueDigits: datatype.Integer64(digits), Exponent: datatype.Integer32(exponent),
		},
	}}
}

func TestParseUnitCost(t *testing.T) {
	for text, want := range map[string]charging_datatype.UnitCost{
		"1":                    {ValueDigits: 1},
		"+1":                   {ValueDigits: 1},
		"0":                    {},
		"0.0":                  {},
		"0.05":                 {ValueDigits: 5, Exponent: -2},
		"1.50":                 {ValueDigits: 15, Exponent: -1},
		"100":                  {ValueDigits: 100},
		"4294967295":           {ValueDigits: math.MaxUint32},
		"0.000000000000000001": {ValueDigits: 1, Exponent: -18},
	} {
		got, err := ParseUnitCost(text)
		require.NoError(t, err, text)
		require.Equal(t, want, *got, text)
	}
	for _, text := range []string{
		"", ".", "+", "abc", " 1", "-1", "++1", "1e3", "1.2.3", "1.-5", "4294967296", "0.0000000000000000001",
	} {
		_, err := ParseUnitCost(text)
		require.Error(t, err, text)
	}
}

func TestTariffUnitCost(t *testing.T) {
	scale := func(digits int64, exponent int32) *charging_datatype.ScaleFactor {
		return &charging_datatype.ScaleFactor{
			ValueDigits: datatype.Integer64(digits), Exponent: datatype.Integer32(exponent),
		}
	}
	for _, tc := range []struct {
		name   string
		tariff *charging_datatype.MonetaryTariff
		want   UnitCost
	}{
		{"fraction", tariffOf(150, -2, nil), UnitCost{Digits: 15, Decimals: 1}},
		{"positive exponent", tariffOf(3, 2, nil), UnitCost{Digits: 300}},
		{"scale of one", tariffOf(5, -2, scale(1, 0)), UnitCost{Digits: 5, Decimals: 2}},
		{"scale", tariffOf(5, -2, scale(3, -1)), UnitCost{Digits: 15, Decimals: 3}},
		{"exponents cancel", tariffOf(5, -20, scale(1, 20)), UnitCost{Digits: 5}},
		{"scale of zero", tariffOf(5, -2, scale(0, 0)), UnitCost{}},
	} {
		got, err := TariffUnitCost(tc.tariff)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
	}
	for name, tariff := range map[string]*charging_datatype.MonetaryTariff{
		"no tariff":           nil,
		"no rate element":     {},
		"no unit cost":        {RateElement: &charging_datatype.RateElement{}},
		"negative cost":       tariffOf(-1, 0, nil),
		"negative scale":      tariffOf(1, 0, scale(-1, 0)),
		"product overflow":    tariffOf(math.MaxInt64, 0, scale(4, 0)),
		"above Unsigned32":    tariffOf(math.MaxUint32+1, 0, nil),
		"exponent too large":  tariffOf(1, math.MaxInt32, scale(1, math.MaxInt32)),
		"exponent too small":  tariffOf(1, math.MinInt32, scale(1, math.MinInt32)),
		"too many decimals":   tariffOf(1, -10, scale(1, -9)),
		"above BSON integers": tariffOf(math.MaxInt64, -18, scale(3, -1)),
	} {
		_, err := TariffUnitCost(tariff)
		require.Error(t, err, name)
	}
}

func TestUnitCostSaturates(t *testing.T) {
	require.Equal(t, uint64(1<<40)*1000, UnitCost{Digits: 1000}.Amount(1<<40))
	require.Equal(t, uint64(math.MaxInt64), UnitCost{Digits: 2}.Amount(math.MaxUint64))
	require.Equal(t, uint64(math.MaxInt64), UnitCost{Digits: 4}.Amount(1<<62))
	require.Equal(t, uint64(math.MaxUint64), UnitCost{Digits: 1, Decimals: 18}.Units(math.MaxUint32))
	require.Equal(t, uint64(math.MaxUint64), UnitCost{}.Units(0))
}

// Amount, Charge and Units agree with exact rational arithmetic.
func TestUnitCostMatchesExactArithmetic(t *testing.T) {
	random := rand.New(rand.NewSource(1277))
	for range 2000 {
		decimals := uint32(random.Intn(maxUnitCostDecimals + 1))
		cost, err := newUnitCost(uint64(random.Int63())>>random.Intn(63), -int64(decimals))
		if err != nil || cost.IsZero() {
			continue
		}
		rational := new(big.Rat).SetFrac(
			new(big.Int).SetUint64(cost.Digits), new(big.Int).SetUint64(cost.denominator()))

		paid, overpaid, exact := new(big.Int), uint64(0), new(big.Rat)
		for range 5 {
			units := uint64(random.Int63n(1<<30)) >> random.Intn(30) // below saturation
			var amount uint64
			amount, overpaid = cost.Charge(units, overpaid)
			paid.Add(paid, new(big.Int).SetUint64(amount))
			exact.Add(exact, new(big.Rat).Mul(rational, new(big.Rat).SetInt(new(big.Int).SetUint64(units))))
			// paid - exact == overpaid / 10^18, and below one unit.
			over := new(big.Rat).Sub(new(big.Rat).SetInt(paid), exact)
			require.Zero(t, over.Cmp(new(big.Rat).SetFrac(
				new(big.Int).SetUint64(overpaid), new(big.Int).SetUint64(roundingScale))))
			require.Less(t, overpaid, roundingScale)
		}

		amount := uint64(random.Int63n(math.MaxUint32))
		units := cost.Units(amount)
		if units == math.MaxUint64 {
			continue
		}
		price := func(units uint64) *big.Rat {
			return new(big.Rat).Mul(rational, new(big.Rat).SetInt(new(big.Int).SetUint64(units)))
		}
		limit := new(big.Rat).SetInt(new(big.Int).SetUint64(amount))
		require.LessOrEqual(t, price(units).Cmp(limit), 0)
		require.Positive(t, price(units+1).Cmp(limit))
	}
}

func TestQuotaStateSnapshotKeepsTheUnitCost(t *testing.T) {
	want := QuotaState{Known: true, UnitCost: UnitCost{Digits: math.MaxInt64, Decimals: 18}, Overpaid: roundingScale - 1}
	body, err := EncodeSnapshot(want)
	require.NoError(t, err)
	var got QuotaState
	require.NoError(t, DecodeSnapshot(body, &got))
	require.Equal(t, want, got)
}
