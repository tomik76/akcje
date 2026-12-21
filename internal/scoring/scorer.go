package scoring

import (
	"math"

	"github.com/tomik76/akcje/internal/analyzer"
	"github.com/tomik76/akcje/internal/models"
)

const (
	weightFundamentals = 0.30
	weightInsider      = 0.15
	weightCatalysts    = 0.25
	weightSentiment    = 0.15
	weightMacro        = 0.15

	minProbUp = 0.25
	maxProbUp = 0.75
)

// Evaluate computes the weighted company score (0-100), calibrated 4-week up/down
// probability, and a short summary string.
func Evaluate(
	fin *models.FinancialSnapshot,
	ins *models.InsiderSummary,
	sig *analyzer.Signal,
) (models.ScoreBreakdown, models.Forecast4W, string) {
	sb := models.ScoreBreakdown{
		Fundamentals: scoreFundamentals(fin),
		InsiderFlow:  scoreInsider(ins),
		Catalysts:    50.0,
		Sentiment:    50.0,
		MacroFit:     50.0,
	}

	var drivers, risks []string
	summary := "Quantitative-only or LLM fallback (catalyst, sentiment, and macro defaulted to neutral 50)."

	if sig != nil {
		sb.Catalysts = clamp(sig.CatalystScore, 0, 100)
		sb.Sentiment = clamp(sig.SentimentScore, 0, 100)
		sb.MacroFit = clamp(sig.MacroFitScore, 0, 100)
		drivers = sig.KeyDrivers
		risks = sig.KeyRisks
		summary = sig.Summary
	}

	total := sb.Fundamentals*weightFundamentals +
		sb.InsiderFlow*weightInsider +
		sb.Catalysts*weightCatalysts +
		sb.Sentiment*weightSentiment +
		sb.MacroFit*weightMacro
	sb.TotalScore = round1(clamp(total, 0, 100))
	sb.Fundamentals = round1(sb.Fundamentals)
	sb.InsiderFlow = round1(sb.InsiderFlow)
	sb.Catalysts = round1(sb.Catalysts)
	sb.Sentiment = round1(sb.Sentiment)
	sb.MacroFit = round1(sb.MacroFit)

	// Milder logistic slope (0.035) prevents high-growth watchlists from pinning at 75%.
	rawProbUp := 1.0 / (1.0 + math.Exp(-0.035*(sb.TotalScore-50.0)))
	probUp := math.Round(clamp(rawProbUp, minProbUp, maxProbUp)*1000) / 1000
	probDown := math.Round((1.0-probUp)*1000) / 1000

	coverage := 0
	if fin != nil {
		coverage++
	}
	if ins != nil && ins.FilingsScanned > 0 {
		coverage++
	}
	if sig != nil {
		coverage++
	}

	confidence := "low"
	if coverage >= 3 {
		confidence = "high"
	} else if coverage == 2 {
		confidence = "medium"
	}

	fc := models.Forecast4W{
		HorizonDays: 28,
		ProbUp:      probUp,
		ProbDown:    probDown,
		Confidence:  confidence,
		KeyDrivers:  drivers,
		KeyRisks:    risks,
	}

	return sb, fc, summary
}

// scoreFundamentals uses smooth tanh curves centered on healthy baselines
// (10% YoY growth, 12% operating margin) so elite issuers separate cleanly below 100.
func scoreFundamentals(fin *models.FinancialSnapshot) float64 {
	if fin == nil {
		return 50.0
	}
	score := 50.0
	score += math.Tanh((fin.RevenueYoYPct-10.0)/35.0) * 24.0
	score += math.Tanh((fin.OperatingMargin-12.0)/22.0) * 18.0

	if fin.CashAndEquiv > fin.LongTermDebt && fin.LongTermDebt >= 0 {
		score += 5.0
	} else if fin.CashAndEquiv > 0 && fin.LongTermDebt > fin.CashAndEquiv*4.0 {
		score -= 5.0
	}

	return clamp(score, 0, 100)
}

// scoreInsider treats open-market buys much more strongly than routine executive sales
// (which are frequently pre-scheduled 10b5-1 diversification plans).
func scoreInsider(ins *models.InsiderSummary) float64 {
	if ins == nil || (ins.BuysCount == 0 && ins.SellsCount == 0) {
		return 50.0
	}
	score := 50.0

	if ins.NetValueUSD > 0 {
		score += math.Tanh(ins.NetValueUSD/5_000_000.0) * 25.0
	} else if ins.NetValueUSD < 0 {
		score -= math.Tanh((-ins.NetValueUSD)/100_000_000.0) * 10.0
	}

	switch {
	case ins.DistinctBuyers >= 3:
		score += 14.0
	case ins.DistinctBuyers >= 2:
		score += 8.0
	}

	if ins.BuysCount == 0 && ins.DistinctSellers >= 3 {
		score -= 4.0
	}

	return clamp(score, 0, 100)
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
