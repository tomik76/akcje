package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tomik76/akcje/internal/models"
)

const (
	submissionsURLTemplate  = "https://data.sec.gov/submissions/CIK%s.json"
	companyFactsURLTemplate = "https://data.sec.gov/api/xbrl/companyfacts/CIK%s.json"
	archiveURLTemplate      = "https://www.sec.gov/Archives/edgar/data/%s/%s/%s"

	maxSubmissionsBytes = 25 << 20 // 25 MiB safety cap
	maxFactsBytes       = 40 << 20 // 40 MiB safety cap
)

// EDGARClient queries SEC EDGAR JSON APIs with rate limiting and required User-Agent.
type EDGARClient struct {
	httpClient *http.Client
	userAgent  string
	minDelay   time.Duration

	mu      sync.Mutex
	lastReq time.Time
}

// NewEDGARClient creates a rate-limited SEC EDGAR client (5 req/s max).
func NewEDGARClient(userAgent string) (*EDGARClient, error) {
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		return nil, fmt.Errorf("SEC User-Agent is required (example: akcje/0.1 your-email@domain.com)")
	}
	return &EDGARClient{
		httpClient: &http.Client{Timeout: 25 * time.Second},
		userAgent:  ua,
		minDelay:   200 * time.Millisecond,
	}, nil
}

type submissionsResponse struct {
	CIK     string `json:"cik"`
	Name    string `json:"name"`
	Filings struct {
		Recent recentFilings `json:"recent"`
	} `json:"filings"`
}

type recentFilings struct {
	AccessionNumber []string          `json:"accessionNumber"`
	FilingDate      []string          `json:"filingDate"`
	ReportDate      []string          `json:"reportDate"`
	Form            []string          `json:"form"`
	PrimaryDocument []string          `json:"primaryDocument"`
	Items           []json.RawMessage `json:"items"`
}

// FetchRecentFilings returns the newest SEC filings matching allowedForms.
func (c *EDGARClient) FetchRecentFilings(ctx context.Context, comp models.Company, allowedForms []string, limit int) ([]models.SECFiling, error) {
	url := fmt.Sprintf(submissionsURLTemplate, comp.CIK)

	var resp submissionsResponse
	if err := c.getJSON(ctx, url, maxSubmissionsBytes, &resp); err != nil {
		return nil, fmt.Errorf("fetch submissions for %s (%s): %w", comp.Ticker, comp.CIK, err)
	}

	allowed := make(map[string]bool, len(allowedForms))
	for _, f := range allowedForms {
		allowed[strings.ToUpper(strings.TrimSpace(f))] = true
	}

	r := resp.Filings.Recent
	n := len(r.AccessionNumber)
	cikNoZeros := strings.TrimLeft(comp.CIK, "0")
	if cikNoZeros == "" {
		cikNoZeros = "0"
	}

	out := make([]models.SECFiling, 0, limit)
	for i := 0; i < n; i++ {
		if i >= len(r.Form) || i >= len(r.FilingDate) || i >= len(r.PrimaryDocument) {
			break
		}
		form := strings.ToUpper(strings.TrimSpace(r.Form[i]))
		if len(allowed) > 0 && !allowed[form] {
			continue
		}

		accn := r.AccessionNumber[i]
		accnNoDash := strings.ReplaceAll(accn, "-", "")
		primaryDoc := r.PrimaryDocument[i]

		var reportDate string
		if i < len(r.ReportDate) {
			reportDate = r.ReportDate[i]
		}
		var items []string
		if i < len(r.Items) {
			items = parseItems(r.Items[i])
		}

		out = append(out, models.SECFiling{
			CIK:             comp.CIK,
			Ticker:          comp.Ticker,
			AccessionNumber: accn,
			Form:            form,
			FilingDate:      r.FilingDate[i],
			ReportDate:      reportDate,
			PrimaryDocument: primaryDoc,
			PrimaryDocURL:   fmt.Sprintf(archiveURLTemplate, cikNoZeros, accnNoDash, primaryDoc),
			Items:           items,
		})

		if limit > 0 && len(out) >= limit {
			break
		}
	}

	return out, nil
}

type companyFactsResponse struct {
	Facts struct {
		USGAAP map[string]struct {
			Units map[string][]xbrlFact `json:"units"`
		} `json:"us-gaap"`
	} `json:"facts"`
}

type xbrlFact struct {
	Start string  `json:"start"`
	End   string  `json:"end"`
	Val   float64 `json:"val"`
	Form  string  `json:"form"`
	Filed string  `json:"filed"`
}

// FetchLatestFinancials retrieves the latest single-quarter income statement figures
// (plus latest balance-sheet cash and long-term debt) from SEC XBRL companyfacts.
func (c *EDGARClient) FetchLatestFinancials(ctx context.Context, comp models.Company) (*models.FinancialSnapshot, error) {
	url := fmt.Sprintf(companyFactsURLTemplate, comp.CIK)

	var resp companyFactsResponse
	if err := c.getJSON(ctx, url, maxFactsBytes, &resp); err != nil {
		return nil, fmt.Errorf("fetch companyfacts for %s (%s): %w", comp.Ticker, comp.CIK, err)
	}

	gaap := resp.Facts.USGAAP
	if len(gaap) == 0 {
		return nil, fmt.Errorf("no us-gaap facts found for %s", comp.Ticker)
	}

	snap := &models.FinancialSnapshot{}

	revTags := []string{
		"RevenueFromContractWithCustomerExcludingAssessedTax",
		"RevenueFromContractWithCustomerIncludingAssessedTax",
		"Revenues",
		"SalesRevenueNet",
		"SalesRevenueGoodsNet",
		"RevenuesNetOfInterestExpense",
		"TotalRevenuesAndOtherIncome",
	}
	if revFact, chosenTag, ok := latestQuarterlyFact(gaap, revTags, "USD", true, ""); ok {
		snap.PeriodEnd = revFact.End
		snap.Revenue = revFact.Val

		if prior, ok := priorYearQuarterlyFact(gaap[chosenTag].Units["USD"], revFact.End); ok && prior.Val > 0 {
			snap.RevenueYoYPct = ((revFact.Val - prior.Val) / prior.Val) * 100.0
		}
	}

	// Fallback to pre-tax continuing operations income for issuers (e.g. LLY, HOOD)
	// that do not tag a standalone OperatingIncomeLoss subtotal.
	opTags := []string{
		"OperatingIncomeLoss",
		"IncomeLossFromContinuingOperationsBeforeIncomeTaxesExtraordinaryItemsNoncontrollingInterest",
		"IncomeLossFromContinuingOperationsBeforeIncomeTaxesMinorityInterestAndIncomeLossFromEquityMethodInvestments",
	}
	if opFact, _, ok := latestQuarterlyFact(gaap, opTags, "USD", false, snap.PeriodEnd); ok {
		snap.OperatingInc = opFact.Val
		if snap.PeriodEnd == "" {
			snap.PeriodEnd = opFact.End
		}
	}
	if snap.Revenue > 0 {
		snap.OperatingMargin = (snap.OperatingInc / snap.Revenue) * 100.0
	}

	if netFact, _, ok := latestQuarterlyFact(gaap, []string{"NetIncomeLoss"}, "USD", false, snap.PeriodEnd); ok {
		snap.NetIncome = netFact.Val
	}

	if epsFact, _, ok := latestQuarterlyFact(gaap, []string{"EarningsPerShareDiluted"}, "USD/shares", false, snap.PeriodEnd); ok {
		snap.DilutedEPS = epsFact.Val
	}

	if cashFact, ok := latestInstantFact(gaap, []string{"CashAndCashEquivalentsAtCarryingValue"}, "USD"); ok {
		snap.CashAndEquiv = cashFact.Val
	}

	debtTags := []string{
		"LongTermDebtNoncurrent",
		"LongTermDebt",
		"LongTermDebtAndCapitalLeaseObligations",
		"LongTermDebtAndFinanceLeaseObligations",
	}
	if debtFact, ok := latestInstantFact(gaap, debtTags, "USD"); ok {
		snap.LongTermDebt = debtFact.Val
	}

	return snap, nil
}

func (c *EDGARClient) getJSON(ctx context.Context, url string, maxBytes int64, dst any) error {
	if err := c.waitTurn(ctx); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, url, strings.TrimSpace(string(snippet)))
	}

	limited := io.LimitReader(resp.Body, maxBytes)
	if err := json.NewDecoder(limited).Decode(dst); err != nil {
		return fmt.Errorf("decode JSON from %s: %w", url, err)
	}
	return nil
}

func (c *EDGARClient) waitTurn(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if wait := time.Until(c.lastReq.Add(c.minDelay)); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	c.lastReq = time.Now()
	return nil
}

func latestQuarterlyFact(
	gaap map[string]struct {
		Units map[string][]xbrlFact `json:"units"`
	},
	tags []string,
	unit string,
	mustBePositive bool,
	preferredEnd string,
) (xbrlFact, string, bool) {
	if preferredEnd != "" {
		if f, tag, ok := pickFactForEnd(gaap, tags, unit, mustBePositive, preferredEnd); ok {
			return f, tag, true
		}
	}

	var best xbrlFact
	var bestTag string
	var found bool

	for _, tag := range tags {
		concept, ok := gaap[tag]
		if !ok {
			continue
		}
		for _, f := range concept.Units[unit] {
			if !isReportForm(f.Form) || !isSingleQuarter(f.Start, f.End) {
				continue
			}
			if mustBePositive && f.Val <= 0 {
				continue
			}
			if !found ||
				f.End > best.End ||
				(f.End == best.End && f.Filed > best.Filed) ||
				(f.End == best.End && f.Filed == best.Filed && mustBePositive && f.Val > best.Val) {
				best = f
				bestTag = tag
				found = true
			}
		}
	}
	return best, bestTag, found
}

func pickFactForEnd(
	gaap map[string]struct {
		Units map[string][]xbrlFact `json:"units"`
	},
	tags []string,
	unit string,
	mustBePositive bool,
	targetEnd string,
) (xbrlFact, string, bool) {
	for _, tag := range tags {
		concept, ok := gaap[tag]
		if !ok {
			continue
		}
		var best xbrlFact
		var found bool
		for _, f := range concept.Units[unit] {
			if !isReportForm(f.Form) || !isSingleQuarter(f.Start, f.End) || f.End != targetEnd {
				continue
			}
			if mustBePositive && f.Val <= 0 {
				continue
			}
			if !found || f.Filed > best.Filed || (f.Filed == best.Filed && mustBePositive && f.Val > best.Val) {
				best = f
				found = true
			}
		}
		if found {
			return best, tag, true
		}
	}
	return xbrlFact{}, "", false
}

func priorYearQuarterlyFact(facts []xbrlFact, currentEnd string) (xbrlFact, bool) {
	curDate, err := time.Parse("2006-01-02", currentEnd)
	if err != nil {
		return xbrlFact{}, false
	}

	var best xbrlFact
	var bestDist float64
	var found bool

	for _, f := range facts {
		if !isReportForm(f.Form) || !isSingleQuarter(f.Start, f.End) || f.Val <= 0 {
			continue
		}
		endDate, err := time.Parse("2006-01-02", f.End)
		if err != nil {
			continue
		}
		daysAgo := curDate.Sub(endDate).Hours() / 24
		if daysAgo < 340 || daysAgo > 390 {
			continue
		}

		dist := daysAgo - 365
		if dist < 0 {
			dist = -dist
		}
		if !found || dist < bestDist || (dist == bestDist && f.Filed > best.Filed) {
			best = f
			bestDist = dist
			found = true
		}
	}
	return best, found
}

func latestInstantFact(
	gaap map[string]struct {
		Units map[string][]xbrlFact `json:"units"`
	},
	tags []string,
	unit string,
) (xbrlFact, bool) {
	var best xbrlFact
	var found bool

	for _, tag := range tags {
		concept, ok := gaap[tag]
		if !ok {
			continue
		}
		for _, f := range concept.Units[unit] {
			if f.Start != "" || f.End == "" || !isReportForm(f.Form) {
				continue
			}
			if !found || f.End > best.End || (f.End == best.End && f.Filed > best.Filed) {
				best = f
				found = true
			}
		}
	}
	return best, found
}

func isReportForm(form string) bool {
	switch form {
	case "10-Q", "10-K", "10-Q/A", "10-K/A":
		return true
	default:
		return false
	}
}

func isSingleQuarter(start, end string) bool {
	if start == "" || end == "" {
		return false
	}
	s, err := time.Parse("2006-01-02", start)
	if err != nil {
		return false
	}
	e, err := time.Parse("2006-01-02", end)
	if err != nil {
		return false
	}
	days := e.Sub(s).Hours() / 24
	return days >= 70 && days <= 115
}

func parseItems(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single) != "" {
		return []string{strings.TrimSpace(single)}
	}
	return nil
}
