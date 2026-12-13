package billingexpr

import (
	"fmt"
	"math"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
)

// quotaConversion converts raw expression output to quota based on the
// expression version. This is the central dispatch point for future versions
// that may use a different conversion formula.
func quotaConversion(exprOutput float64, snap *BillingSnapshot) float64 {
	if snap.TaskUsageBilling {
		return exprOutput * snap.QuotaPerUnit
	}
	switch snap.ExprVersion {
	default: // v1: coefficients are $/1M tokens prices
		return quotaProduct(exprOutput, snap.QuotaPerUnit, -6)
	}
}

// quotaProduct applies a decimal rate without rounding intermediate quota to
// whole units. Non-finite values must reach the existing quota clamp rather
// than panic during conversion to decimal.
func quotaProduct(amount, rate float64, shift int32) float64 {
	if math.IsNaN(amount) || math.IsNaN(rate) || math.IsInf(amount, 0) || math.IsInf(rate, 0) {
		return amount * rate
	}
	if rate == 1 && shift == 0 {
		return amount
	}
	return decimal.NewFromFloat(amount).Mul(decimal.NewFromFloat(rate)).Shift(shift).InexactFloat64()
}

// UpdateEstimate records the initial reservation or an image quantity retry.
// Only token-priced reservations use the multiplier. Older snapshots omit it.
func (snap *BillingSnapshot) UpdateEstimate(cost float64, trace TraceResult, groupRatio float64) error {
	before := quotaConversion(cost, snap)
	if trace.BillingUnit != BillingUnitRequest && snap.PreConsumeMultiplier != 0 {
		before = quotaProduct(before, snap.PreConsumeMultiplier, 0)
	}
	after, err := EstimatedGroupQuota(before, groupRatio)
	if err != nil {
		return err
	}
	snap.EstimatedImageCount = trace.ImageCount
	snap.EstimatedQuotaBeforeGroup = before
	snap.EstimatedQuotaAfterGroup = after
	snap.EstimatedTier = trace.MatchedTier
	snap.EstimatedBillingUnit = trace.BillingUnit
	snap.EstimatedFixedPrice = trace.FixedPrice
	snap.GroupRatio = groupRatio
	return nil
}

// EstimatedGroupQuota applies the selected group to the frozen reservation.
func EstimatedGroupQuota(before, groupRatio float64) (int, error) {
	return QuotaRoundStrict(quotaProduct(before, groupRatio, 0))
}

// ComputeTieredQuota runs the Expr from a frozen BillingSnapshot against
// actual token counts and returns the settlement result.
func ComputeTieredQuota(snap *BillingSnapshot, params TokenParams) (TieredResult, error) {
	return ComputeTieredQuotaWithRequest(snap, params, RequestInput{})
}

func ComputeTieredQuotaWithRequest(snap *BillingSnapshot, params TokenParams, request RequestInput) (TieredResult, error) {
	if snap.TaskUsageBilling && UsesFixedPricingByHash(snap.ExprString, snap.ExprHash) {
		return TieredResult{}, fmt.Errorf("fixed pricing is not supported for task usage expressions")
	}
	cost, trace, err := RunExprByHashWithRequest(snap.ExprString, snap.ExprHash, params, request)
	if err != nil {
		return TieredResult{}, err
	}

	quotaBeforeGroup := quotaConversion(cost, snap)
	groupCost := quotaBeforeGroup * snap.GroupRatio
	if !snap.TaskUsageBilling {
		groupCost = quotaProduct(quotaBeforeGroup, snap.GroupRatio, 0)
	}
	afterGroup, clamp := common.QuotaRoundChecked(groupCost)
	crossed := trace.MatchedTier != snap.EstimatedTier

	result := TieredResult{
		ImageCount:             trace.ImageCount,
		BillingUnit:            trace.BillingUnit,
		FixedPrice:             trace.FixedPrice,
		ActualQuotaBeforeGroup: quotaBeforeGroup,
		ActualQuotaAfterGroup:  afterGroup,
		MatchedTier:            trace.MatchedTier,
		RequestRules:           trace.RequestRules,
		CrossedTier:            crossed,
		Clamp:                  clamp,
	}
	if trace.BillingUnit == BillingUnitToken && UsedVarsByHash(snap.ExprString, snap.ExprHash)["img_cr"] {
		result.BillingTokens = &params
	}
	return result, nil
}
