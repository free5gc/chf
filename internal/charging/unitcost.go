package charging

import (
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"

	"github.com/fiorix/go-diameter/diam/datatype"

	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
)

const (
	// maxUnitCostDecimals keeps every denominator, and the sum of two
	// roundings in Charge, inside uint64.
	maxUnitCostDecimals = 18
	roundingScale       = uint64(1e18)
)

// UnitCost is the exact price of one service unit, Digits / 10^Decimals
// monetary units. The monetary unit is the one the account balance is kept in;
// only an amount is rounded to it, never the unit cost itself.
type UnitCost struct {
	Digits   uint64
	Decimals uint32
}

// ParseUnitCost reads a decimal tariff such as "3" or "0.015" into the
// Unit-Cost AVP: Value-Digits × 10^Exponent, with a negative Exponent for
// decimal places (RFC 8506 clauses 8.8 to 8.10).
func ParseUnitCost(text string) (*charging_datatype.UnitCost, error) {
	whole, fraction, _ := strings.Cut(strings.TrimPrefix(text, "+"), ".")
	fraction = strings.TrimRight(fraction, "0")
	digits, err := strconv.ParseUint(whole+fraction, 10, 63)
	if err != nil {
		return nil, fmt.Errorf("invalid unit cost %q: %w", text, err)
	}
	cost := &charging_datatype.UnitCost{
		ValueDigits: datatype.Integer64(digits),
		Exponent:    datatype.Integer32(-len(fraction)),
	}
	if _, err = newUnitCost(digits, -int64(len(fraction))); err != nil {
		return nil, fmt.Errorf("invalid unit cost %q: %w", text, err)
	}
	return cost, nil
}

// TariffUnitCost returns the unit cost of a tariff: its rate element
// multiplied by its Scale-Factor (TS 32.299 clause 7.2.47). Scale-Factor is
// optional, and without it the rate element applies unscaled.
func TariffUnitCost(tariff *charging_datatype.MonetaryTariff) (UnitCost, error) {
	if tariff == nil || tariff.RateElement == nil || tariff.RateElement.UnitCost == nil {
		return UnitCost{}, fmt.Errorf("rating response is missing unit cost")
	}
	cost := tariff.RateElement.UnitCost
	digits, exponent := int64(cost.ValueDigits), int64(cost.Exponent)
	factor := int64(1)
	if scale := tariff.ScaleFactor; scale != nil {
		factor = int64(scale.ValueDigits)
		exponent += int64(scale.Exponent)
	}
	if digits < 0 || factor < 0 {
		return UnitCost{}, fmt.Errorf("negative unit cost %d or scale factor %d", digits, factor)
	}
	hi, product := bits.Mul64(uint64(digits), uint64(factor))
	if hi != 0 {
		return UnitCost{}, fmt.Errorf("unit cost %d with scale factor %d is out of range", digits, factor)
	}
	return newUnitCost(product, exponent)
}

// newUnitCost normalizes digits × 10^exponent, so equal costs compare equal.
// A cost above Unsigned32 is refused: the Price AVP could not carry one unit.
func newUnitCost(digits uint64, exponent int64) (UnitCost, error) {
	if digits == 0 {
		return UnitCost{}, nil
	}
	for exponent < 0 && digits%10 == 0 {
		digits /= 10
		exponent++
	}
	for ; exponent > 0; exponent-- {
		if digits > math.MaxUint32/10 {
			return UnitCost{}, fmt.Errorf("unit cost exceeds Unsigned32")
		}
		digits *= 10
	}
	if exponent < -maxUnitCostDecimals {
		return UnitCost{}, fmt.Errorf("unit cost has more than %d decimal places", maxUnitCostDecimals)
	}
	cost := UnitCost{Digits: digits, Decimals: uint32(-exponent)}
	// Snapshots store integers as BSON int64.
	if digits > math.MaxInt64 || cost.Amount(1) > math.MaxUint32 {
		return UnitCost{}, fmt.Errorf("unit cost exceeds Unsigned32")
	}
	return cost, nil
}

func (c UnitCost) IsZero() bool {
	return c.Digits == 0
}

func (c UnitCost) denominator() uint64 {
	denominator := uint64(1)
	for range c.Decimals {
		denominator *= 10
	}
	return denominator
}

// Amount returns the price of units in whole monetary units. A fraction is
// rounded up, so that usage is never free at a cost above zero. The result
// saturates at math.MaxInt64, the largest balance the account function holds.
func (c UnitCost) Amount(units uint64) uint64 {
	amount, _ := c.Charge(units, 0)
	return amount
}

// Charge is Amount for usage reported in parts. overpaid is what earlier
// parts paid above their exact price, in 10^-18 monetary units; it is used
// before another whole unit is charged. The new overpaid amount is returned,
// always below one monetary unit, so rounding does not add up over reports.
func (c UnitCost) Charge(units, overpaid uint64) (uint64, uint64) {
	denominator := c.denominator()
	hi, lo := bits.Mul64(units, c.Digits)
	if hi >= denominator {
		return math.MaxInt64, 0
	}
	amount, remainder := bits.Div64(hi, lo, denominator)
	if amount >= math.MaxInt64 {
		return math.MaxInt64, 0
	}
	if remainder > 0 {
		amount++
		overpaid += (denominator - remainder) * (roundingScale / denominator)
		if overpaid >= roundingScale {
			amount--
			overpaid -= roundingScale
		}
	}
	return amount, overpaid
}

// Units returns how many whole service units amount pays for. It saturates at
// math.MaxUint64, which is also the answer at a cost of zero.
func (c UnitCost) Units(amount uint64) uint64 {
	hi, lo := bits.Mul64(amount, c.denominator())
	if hi >= c.Digits {
		return math.MaxUint64
	}
	units, _ := bits.Div64(hi, lo, c.Digits)
	return units
}
