package models

import "time"

// Company defines a tracked US-listed SEC filer.
type Company struct {
	Ticker   string `json:"ticker"`
	Name     string `json:"name"`
	Exchange string `json:"exchange"`
	CIK      string `json:"cik"` // 10-digit zero-padded string, e.g. "0001045810"
	Sector   string `json:"sector"`
	Theme    string `json:"theme"`
}

// SECFiling holds metadata and links for a single EDGAR submission.
type SECFiling struct {
	CIK             string   `json:"cik"`
	Ticker          string   `json:"ticker"`
	AccessionNumber string   `json:"accession_number"`
	Form            string   `json:"form"` // e.g. "10-K", "10-Q", "8-K", "4"
	FilingDate      string   `json:"filing_date"`
	ReportDate      string   `json:"report_date"`
	PrimaryDocument string   `json:"primary_document"`
	PrimaryDocURL   string   `json:"primary_doc_url"`
	Items           []string `json:"items,omitempty"` // 8-K item codes, e.g. "2.02"
}

// FinancialSnapshot captures key XBRL figures extracted from SEC companyfacts.
type FinancialSnapshot struct {
	PeriodEnd       string  `json:"period_end"`
	Revenue         float64 `json:"revenue"`
	RevenueYoYPct   float64 `json:"revenue_yoy_pct"`
	OperatingInc    float64 `json:"operating_income"`
	NetIncome       float64 `json:"net_income"`
	DilutedEPS      float64 `json:"diluted_eps"`
	CashAndEquiv    float64 `json:"cash_and_equiv"`
	LongTermDebt    float64 `json:"long_term_debt"`
	OperatingMargin float64 `json:"operating_margin"`
}

// InsiderTransaction captures a single open-market Form 4 buy ("P") or sale ("S").
type InsiderTransaction struct {
	OwnerName       string  `json:"owner_name"`
	Role            string  `json:"role"`
	TransactionDate string  `json:"transaction_date"`
	Code            string  `json:"code"` // "P" = open-market buy, "S" = open-market sale
	Shares          float64 `json:"shares"`
	Price           float64 `json:"price"`
	ValueUSD        float64 `json:"value_usd"`
}

// InsiderSummary aggregates recent open-market Form 4 activity.
type InsiderSummary struct {
	LookbackDays    int                  `json:"lookback_days"`
	FilingsScanned  int                  `json:"filings_scanned"`
	BuysCount       int                  `json:"buys_count"`
	SellsCount      int                  `json:"sells_count"`
	DistinctBuyers  int                  `json:"distinct_buyers"`
	DistinctSellers int                  `json:"distinct_sellers"`
	BuyValueUSD     float64              `json:"buy_value_usd"`
	SellValueUSD    float64              `json:"sell_value_usd"`
	NetValueUSD     float64              `json:"net_value_usd"`
	NotableTrades   []InsiderTransaction `json:"notable_trades,omitempty"`
}

// SourceDocument represents any web article, press release, or filing text chunk.
type SourceDocument struct {
	URL         string    `json:"url"`
	Title       string    `json:"title"`
	SourceType  string    `json:"source_type"` // "sec_filing", "news", "macro"
	PublishedAt time.Time `json:"published_at"`
	Content     string    `json:"content"`
}

// MarketContext captures the macro environment at analysis time.
type MarketContext struct {
	CapturedAt   time.Time `json:"captured_at"`
	SP500Trend   string    `json:"sp500_trend"`
	VIXLevel     float64   `json:"vix_level"`
	TenYearYield float64   `json:"ten_year_yield"`
	FedStance    string    `json:"fed_stance"`
	MacroSummary string    `json:"macro_summary"`
}

// ScoreBreakdown holds weighted sub-scores (each 0-100).
type ScoreBreakdown struct {
	Fundamentals float64 `json:"fundamentals"`
	Catalysts    float64 `json:"catalysts"`    // 8-K events, contracts, earnings momentum
	Sentiment    float64 `json:"sentiment"`    // Tone & market narrative from filings
	InsiderFlow  float64 `json:"insider_flow"` // Form 4 open-market cluster activity
	MacroFit     float64 `json:"macro_fit"`
	TotalScore   float64 `json:"total_score"` // Weighted 0-100
}

// Forecast4W represents the 4-week directional probability estimate.
type Forecast4W struct {
	HorizonDays int      `json:"horizon_days"` // 28 calendar days
	ProbUp      float64  `json:"prob_up"`      // 0.0 - 1.0
	ProbDown    float64  `json:"prob_down"`    // 0.0 - 1.0 (ProbUp + ProbDown = 1.0)
	Confidence  string   `json:"confidence"`   // "low", "medium", "high"
	KeyDrivers  []string `json:"key_drivers"`
	KeyRisks    []string `json:"key_risks"`
}

// AnalysisResult is the persisted snapshot produced for each company run.
type AnalysisResult struct {
	GeneratedAt   time.Time          `json:"generated_at"`
	Company       Company            `json:"company"`
	LatestFilings []SECFiling        `json:"latest_filings"`
	Financials    *FinancialSnapshot `json:"financials,omitempty"`
	Insider       *InsiderSummary    `json:"insider,omitempty"`
	Market        MarketContext      `json:"market"`
	Score         ScoreBreakdown     `json:"score"`
	Forecast      Forecast4W         `json:"forecast"`
	Summary       string             `json:"summary"`
	Sources       []string           `json:"sources"`
}
