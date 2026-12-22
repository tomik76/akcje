package scoring

import (
	"math"

	"github.com/tomik76/akcje/internal/analyzer"
	"github.com/tomik76/akcje/internal/models"
)

// HorizonOption describes a supported forecast horizon for UI selectors.
type HorizonOption struct {
	Days  int    `json:"days"`
	Tag   string `json:"tag"`
	Label string `json:"label"`
}

// SupportedHorizons returns all allowed forecast timelines.
func SupportedHorizons() []HorizonOption {
	return []HorizonOption{
		{Days: 1, Tag: "1d", Label: "1 dzień (1d)"},
		{Days: 2, Tag: "2d", Label: "2 dni (2d)"},
		{Days: 3, Tag: "3d", Label: "3 dni (3d)"},
		{Days: 4, Tag: "4d", Label: "4 dni (4d)"},
		{Days: 7, Tag: "1w", Label: "1 tydzień (1w)"},
		{Days: 14, Tag: "2w", Label: "2 tygodnie (2w)"},
		{Days: 28, Tag: "4w", Label: "4 tygodnie (4w)"},
		{Days: 56, Tag: "8w", Label: "8 tygodni (8w)"},
	}
}

// NormalizeHorizon validates days against supported timelines (defaults to 28d).
func NormalizeHorizon(days int) (normDays int, tag string, labelPL string) {
	switch days {
	case 1:
		return 1, "1d", "1 dzień"
	case 2:
		return 2, "2d", "2 dni"
	case 3:
		return 3, "3d", "3 dni"
	case 4:
		return 4, "4d", "4 dni"
	case 7:
		return 7, "1w", "1 tydzień"
	case 14:
		return 14, "2w", "2 tygodnie"
	case 28:
		return 28, "4w", "4 tygodnie"
	case 56:
		return 56, "8w", "8 tygodni"
	default:
		return 28, "4w", "4 tygodnie"
	}
}

type horizonProfile struct {
	wFund     float64
	wInsider  float64
	wCat      float64
	wSent     float64
	wMacro    float64
	slope     float64
	minProbUp float64
	maxProbUp float64
}

func profileForHorizon(days int) horizonProfile {
	switch days {
	case 1:
		return horizonProfile{
			wFund: 0.10, wInsider: 0.05, wCat: 0.35, wSent: 0.30, wMacro: 0.20,
			slope: 0.015, minProbUp: 0.40, maxProbUp: 0.60,
		}
	case 2:
		return horizonProfile{
			wFund: 0.11, wInsider: 0.06, wCat: 0.34, wSent: 0.29, wMacro: 0.20,
			slope: 0.017, minProbUp: 0.39, maxProbUp: 0.61,
		}
	case 3:
		return horizonProfile{
			wFund: 0.13, wInsider: 0.07, wCat: 0.33, wSent: 0.28, wMacro: 0.19,
			slope: 0.018, minProbUp: 0.38, maxProbUp: 0.62,
		}
	case 4:
		return horizonProfile{
			wFund: 0.15, wInsider: 0.08, wCat: 0.33, wSent: 0.26, wMacro: 0.18,
			slope: 0.020, minProbUp: 0.37, maxProbUp: 0.63,
		}
	case 7:
		return horizonProfile{
			wFund: 0.18, wInsider: 0.10, wCat: 0.32, wSent: 0.23, wMacro: 0.17,
			slope: 0.022, minProbUp: 0.35, maxProbUp: 0.65,
		}
	case 14:
		return horizonProfile{
			wFund: 0.24, wInsider: 0.12, wCat: 0.28, wSent: 0.20, wMacro: 0.16,
			slope: 0.028, minProbUp: 0.30, maxProbUp: 0.70,
		}
	case 56:
		return horizonProfile{
			wFund: 0.38, wInsider: 0.18, wCat: 0.20, wSent: 0.10, wMacro: 0.14,
			slope: 0.040, minProbUp: 0.22, maxProbUp: 0.78,
		}
	default: // 28 days (4 weeks)
		return horizonProfile{
			wFund: 0.30, wInsider: 0.15, wCat: 0.25, wSent: 0.15, wMacro: 0.15,
			slope: 0.035, minProbUp: 0.25, maxProbUp: 0.75,
		}
	}
}

// Evaluate computes the weighted company score (0-100), horizon-calibrated up/down
// probability, and summary string.
func Evaluate(
	fin *models.FinancialSnapshot,
	ins *models.InsiderSummary,
	sig *analyzer.Signal,
	horizonDays int,
) (models.ScoreBreakdown, models.Forecast4W, string) {
	normDays, _, _ := NormalizeHorizon(horizonDays)
	prof := profileForHorizon(normDays)

	sb := models.ScoreBreakdown{
		Fundamentals: scoreFundamentals(fin),
		InsiderFlow:  scoreInsider(ins),
		Catalysts:    50.0,
		Sentiment:    50.0,
		MacroFit:     50.0,
	}

	var drivers, risks []string
	summary := "Tryb ilościowy lub fallback LLM (katalizatory, sentyment i makro ustawione neutralnie na 50)."

	if sig != nil {
		sb.Catalysts = clamp(sig.CatalystScore, 0, 100)
		sb.Sentiment = clamp(sig.SentimentScore, 0, 100)
		sb.MacroFit = clamp(sig.MacroFitScore, 0, 100)
		drivers = sig.KeyDrivers
		risks = sig.KeyRisks
		summary = sig.Summary
	}

	total := sb.Fundamentals*prof.wFund +
		sb.InsiderFlow*prof.wInsider +
		sb.Catalysts*prof.wCat +
		sb.Sentiment*prof.wSent +
		sb.MacroFit*prof.wMacro
	sb.TotalScore = round1(clamp(total, 0, 100))
	sb.Fundamentals = round1(sb.Fundamentals)
	sb.InsiderFlow = round1(sb.InsiderFlow)
	sb.Catalysts = round1(sb.Catalysts)
	sb.Sentiment = round1(sb.Sentiment)
	sb.MacroFit = round1(sb.MacroFit)

	rawProbUp := 1.0 / (1.0 + math.Exp(-prof.slope*(sb.TotalScore-50.0)))
	probUp := math.Round(clamp(rawProbUp, prof.minProbUp, prof.maxProbUp)*1000) / 1000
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
		HorizonDays: normDays,
		ProbUp:      probUp,
		ProbDown:    probDown,
		Confidence:  confidence,
		KeyDrivers:  drivers,
		KeyRisks:    risks,
	}

	return sb, fc, summary
}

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
