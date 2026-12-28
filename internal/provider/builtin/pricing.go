package builtin

import (
	"os"
	"strconv"

	"github.com/unleashtheagents/uta/internal/provider"
)

const (
	// DefaultCacheReadMultiplier applies a 90% discount (0.10x regular input
	// price) to cached prompt read tokens when no explicit cache-read price is
	// configured on the model.
	DefaultCacheReadMultiplier = 0.10
	// DefaultCacheWriteMultiplier applies a 1.25x input-price multiplier to
	// prompt-cache creation tokens when no explicit cache-write price is
	// configured on the model.
	DefaultCacheWriteMultiplier = 1.25
)

// geminiPriceFromEnv reads the operator-configured per-1k-token cent rates
// for gemini from environment variables. Returns 0/0 when the operator has
// not opted in, which suppresses USD accounting for gemini calls (the same
// posture as a hardcoded zero, but now explicitly controllable).
//
// Variables (set by the operator in their shell, profile env, or .envrc):
//
//	UTA_GEMINI_INPUT_CENTS_PER_KTOK   — U.S. cents per 1,000 input tokens
//	UTA_GEMINI_OUTPUT_CENTS_PER_KTOK  — U.S. cents per 1,000 output tokens
//
// The gemini CLI does not stream cost the way claude's does, so without
// these the dollar dimension of Budget.MaxUSDCents never trips for gemini.
// We deliberately read process env (not opts.Env / profile env) so the same
// rate applies to every gemini call in the process, matching how an
// operator would set "what does my gemini model cost me right now."
func geminiPriceFromEnv() (inputCentsPerKtok, outputCentsPerKtok int64) {
	return parseNonNegativeInt64Env("UTA_GEMINI_INPUT_CENTS_PER_KTOK"),
		parseNonNegativeInt64Env("UTA_GEMINI_OUTPUT_CENTS_PER_KTOK")
}

// agyPriceFromEnv reads the operator-configured per-1k-token cent rates for
// Google Antigravity CLI (agy), falling back to the gemini rates when the
// agy-specific variables are unset.
func agyPriceFromEnv() (inputCentsPerKtok, outputCentsPerKtok int64) {
	in := parseNonNegativeInt64Env("UTA_AGY_INPUT_CENTS_PER_KTOK")
	out := parseNonNegativeInt64Env("UTA_AGY_OUTPUT_CENTS_PER_KTOK")
	if in == 0 && out == 0 {
		return geminiPriceFromEnv()
	}
	return in, out
}

// priceFromEnv reads the operator-configured per-1k-token cent rates of an
// OpenAI-compatible provider: UTA_<PREFIX>_{INPUT,OUTPUT}_CENTS_PER_KTOK
// (UTA_NEBIUS_... for the Nebius preset). When set they override the
// profile's per-model list prices.
func (p *chatProfile) priceFromEnv() (inputCentsPerKtok, outputCentsPerKtok int64) {
	return parseNonNegativeInt64Env("UTA_" + p.envPrefix + "_INPUT_CENTS_PER_KTOK"),
		parseNonNegativeInt64Env("UTA_" + p.envPrefix + "_OUTPUT_CENTS_PER_KTOK")
}

// NebiusListPrice is a Nebius Token Factory pay-as-you-go list price for one
// Nemotron model, in U.S. cents per one million tokens.
type NebiusListPrice struct {
	InputCentsPerMtok  int64
	OutputCentsPerMtok int64
	// Assumed marks a tier whose price was not published at the time of
	// writing and is carried over from the closest sibling tier.
	Assumed bool
}

// nebiusListPrices holds the built-in per-model list prices (USD per 1M
// tokens, as cents): Ultra $1.00/$3.00, Super $0.30/$0.90, Nano $0.06/$0.24,
// Lightning $0.06/$0.24. Super-VL had no published price and is assumed to
// match Super. Snapshot taken 2026-10-27 from public listings of Nebius Token
// Factory pricing; override with UTA_NEBIUS_{INPUT,OUTPUT}_CENTS_PER_KTOK or
// disable with UTA_NEBIUS_PRICING=off. These exist so that a dollar budget
// (`budget ... $1` in steer, --budget-usd in uta run) actually enforces on
// Nebius calls instead of silently accounting zero.
var nebiusListPrices = map[string]NebiusListPrice{
	NebiusModelUltra:     {InputCentsPerMtok: 100, OutputCentsPerMtok: 300},
	NebiusModelSuper:     {InputCentsPerMtok: 30, OutputCentsPerMtok: 90},
	NebiusModelNano:      {InputCentsPerMtok: 6, OutputCentsPerMtok: 24},
	NebiusModelLightning: {InputCentsPerMtok: 6, OutputCentsPerMtok: 24},
	NebiusModelSuperVL:   {InputCentsPerMtok: 30, OutputCentsPerMtok: 90, Assumed: true},
}

// NebiusListPriceFor returns the built-in list price for a resolved Nebius
// model ID. ok is false for models outside the Nemotron catalog.
func NebiusListPriceFor(model string) (NebiusListPrice, bool) {
	lp, ok := nebiusListPrices[ResolveNebiusModel(model)]
	return lp, ok
}

func (p *chatProfile) pricingDisabled(env []string) bool {
	return isOff(p.setting(env, OptPricing))
}

// NebiusEstimateUSD returns the precise (unrounded) U.S. dollar cost of a
// (tokensIn, tokensOut) pair on the given Nemotron model, using operator env
// rates when set and the built-in list prices otherwise. ok is false when no
// price applies (unknown model, or pricing disabled).
func NebiusEstimateUSD(env []string, model string, tokensIn, tokensOut int64) (usd float64, ok bool) {
	return nebiusProfile.estimateUSD(env, model, tokensIn, tokensOut)
}

// NebiusEstimateUSDWithUsage is like NebiusEstimateUSD but applies prompt-cache
// read/write discounts when u.CacheReadTokens or u.CacheWriteTokens is set.
func NebiusEstimateUSDWithUsage(env []string, model string, u provider.Usage) (usd float64, ok bool) {
	return nebiusProfile.estimateUSDWithUsage(env, model, u)
}

// EstimateUsageUSD computes the exact U.S. dollar cost for a normalized
// provider.Usage against price, applying CacheReadUSDPerMtok (or 90% off
// InputUSDPerMtok) to CacheReadTokens and CacheWriteUSDPerMtok (or 1.25x
// InputUSDPerMtok) to CacheWriteTokens. When both cache counts are zero, the
// result equals standard (TokensIn*Input + TokensOut*Output) / 1e6.
func EstimateUsageUSD(u provider.Usage, price ModelPrice) float64 {
	return calculateUsageUSD(u, price.InputUSDPerMtok, price.OutputUSDPerMtok, price.CacheReadUSDPerMtok, price.CacheWriteUSDPerMtok)
}

func calculateUsageUSD(u provider.Usage, inUSDPerMtok, outUSDPerMtok, cacheReadUSDPerMtok, cacheWriteUSDPerMtok float64) float64 {
	tokensIn := u.TokensIn
	tokensOut := u.TokensOut
	cacheRead := u.CacheReadTokens
	cacheWrite := u.CacheWriteTokens
	if tokensIn < 0 {
		tokensIn = 0
	}
	if tokensOut < 0 {
		tokensOut = 0
	}
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheWrite < 0 {
		cacheWrite = 0
	}
	if cacheRead > tokensIn {
		cacheRead = tokensIn
	}
	rem := tokensIn - cacheRead
	if cacheWrite > rem {
		cacheWrite = rem
	}
	uncachedIn := rem - cacheWrite

	if cacheRead == 0 && cacheWrite == 0 {
		return (float64(tokensIn)*inUSDPerMtok + float64(tokensOut)*outUSDPerMtok) / 1e6
	}

	readRate := cacheReadUSDPerMtok
	if readRate <= 0 && inUSDPerMtok > 0 {
		readRate = inUSDPerMtok * DefaultCacheReadMultiplier
	}
	writeRate := cacheWriteUSDPerMtok
	if writeRate <= 0 && inUSDPerMtok > 0 {
		writeRate = inUSDPerMtok * DefaultCacheWriteMultiplier
	}
	return (float64(uncachedIn)*inUSDPerMtok +
		float64(cacheRead)*readRate +
		float64(cacheWrite)*writeRate +
		float64(tokensOut)*outUSDPerMtok) / 1e6
}

// estimateUSD is the precise (unrounded) U.S. dollar cost of one call on
// this provider: the operator's env rates when set, the profile's list
// price for the model otherwise. ok is false when no price applies.
func (p *chatProfile) estimateUSD(env []string, model string, tokensIn, tokensOut int64) (usd float64, ok bool) {
	return p.estimateUSDWithUsage(env, model, provider.Usage{TokensIn: tokensIn, TokensOut: tokensOut})
}

// estimateUSDWithUsage computes the unrounded U.S. dollar cost of one call
// taking prompt-cache read/write tokens into account. When cache tokens are 0,
// costs are identical to estimateUSD and never inflated.
func (p *chatProfile) estimateUSDWithUsage(env []string, model string, u provider.Usage) (usd float64, ok bool) {
	if p.pricingDisabled(env) {
		return 0, false
	}
	if inK, outK := p.priceFromEnv(); inK > 0 || outK > 0 {
		// inK/outK are cents per 1,000 tokens -> USD per 1M tokens = rate * 10.
		return calculateUsageUSD(u, float64(inK)*10, float64(outK)*10, 0, 0), true
	}
	if p.price == nil {
		return 0, false
	}
	inCents, outCents, ok := p.price(model)
	if !ok {
		return 0, false
	}
	var readCents, writeCents float64
	if p.cachePrice != nil {
		readCents, writeCents, _ = p.cachePrice(model)
	}
	return calculateUsageUSD(u, inCents/100, outCents/100, readCents/100, writeCents/100), true
}

// nebiusEstimateUSDCents is estimateUSDCents for the Nebius preset.
func nebiusEstimateUSDCents(env []string, model string, tokensIn, tokensOut int64) int64 {
	return nebiusProfile.estimateUSDCents(env, model, tokensIn, tokensOut)
}

// estimateUSDCents is the budget-facing integer form: total cost in
// cents, rounded up once over both dimensions so a dollar cap is a
// pessimistic upper bound but tiny calls are not each charged a full cent per
// dimension.
func (p *chatProfile) estimateUSDCents(env []string, model string, tokensIn, tokensOut int64) int64 {
	return p.estimateUSDCentsWithUsage(env, model, provider.Usage{TokensIn: tokensIn, TokensOut: tokensOut})
}

func (p *chatProfile) estimateUSDCentsWithUsage(env []string, model string, u provider.Usage) int64 {
	usd, ok := p.estimateUSDWithUsage(env, model, u)
	if !ok || usd <= 0 {
		return 0
	}
	cents := usd * 100
	whole := int64(cents)
	if float64(whole) < cents {
		whole++
	}
	return whole
}

func parseNonNegativeInt64Env(key string) int64 {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// estimateUSDCents multiplies a (tokensIn, tokensOut) usage pair by per-1k
// cent rates and returns the total. Rounding is ceiling so the budget gate
// treats the estimate as a pessimistic upper bound — same posture the
// gemini provider uses for token estimation. Returns 0 when both rates are
// 0 (operator did not configure pricing).
func estimateUSDCents(tokensIn, tokensOut, inputCentsPerKtok, outputCentsPerKtok int64) int64 {
	if inputCentsPerKtok <= 0 && outputCentsPerKtok <= 0 {
		return 0
	}
	return ceilDivide1k(tokensIn, inputCentsPerKtok) + ceilDivide1k(tokensOut, outputCentsPerKtok)
}

// ceilDivide1k returns ceil(tokens * rate / 1000) for non-negative inputs.
// Negative or zero rates contribute zero so a caller may pass a zero rate
// to disable one dimension without affecting the other.
func ceilDivide1k(tokens, rate int64) int64 {
	if tokens <= 0 || rate <= 0 {
		return 0
	}
	return (tokens*rate + 999) / 1000
}
