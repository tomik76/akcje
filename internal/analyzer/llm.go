package analyzer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tomik76/akcje/internal/models"
)

const (
	DefaultModel    = "gemini-3.5-flash-lite"
	endpointFmt     = "https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent"
	maxLLMRespBytes = 2 << 20
)

var reRetryDelay = regexp.MustCompile(`"retryDelay"\s*:\s*"(\d+(?:\.\d+)?)s"`)

const systemPrompt = `You are a disciplined equity research analyst evaluating US-listed stocks for the requested time horizon (from 1 day up to 8 weeks) using SEC filings, company news, global geopolitical/conflict headlines, and macro context.
Rules:
- Base your assessment strictly on the provided SEC financials, Form 4 insider activity, filing items/text, company news, global world/geopolitical headlines, and macro indicators.
- Explicitly consider whether wars, sanctions, tariffs, export controls, energy shocks, or central bank moves affect this company's sector, supply chain, or valuation.
- Calibrate your reasoning to the requested horizon (short horizons emphasize immediate catalysts, news momentum, geopolitics, and macro; longer horizons emphasize earnings/fundamentals and filings).
- Treat missing or stale data conservatively (keep scores near 50 when evidence is weak or ambiguous).
- Be concise and avoid hype. Never claim certainty about price moves.
- Scores must be between 0 (very bearish) and 100 (very bullish), where 50 is neutral.`

// CompanyInput bundles all data passed to the LLM for one issuer.
type CompanyInput struct {
	Company      models.Company
	AsOfDate     string
	HorizonDays  int
	Financials   *models.FinancialSnapshot
	Insider      *models.InsiderSummary
	Filings      []models.SECFiling
	Latest8KText string
	News         []models.SourceDocument
	WorldNews    []models.SourceDocument
	MacroNote    string
}

// Signal contains structured LLM-extracted qualitative scores and rationale.
type Signal struct {
	CatalystScore  float64  `json:"catalyst_score"`
	SentimentScore float64  `json:"sentiment_score"`
	MacroFitScore  float64  `json:"macro_fit_score"`
	Summary        string   `json:"summary"`
	KeyDrivers     []string `json:"key_drivers"`
	KeyRisks       []string `json:"key_risks"`
}

// Client calls the Gemini generateContent REST API with RPM pacing, thinkingLevel control,
// and structured JSON output.
type Client struct {
	apiKey            string
	model             string
	thinkingLevel     string // uppercase enum to send ("" = omit and use server default)
	effectiveThinking string // lowercase label recorded in reports/predictions
	httpClient        *http.Client
	minDelay          time.Duration

	mu      sync.Mutex
	lastReq time.Time
}

// NewClient constructs a Gemini REST client using the model's default thinking level.
func NewClient(apiKey, model string) (*Client, error) {
	return NewClientWithThinking(apiKey, model, "")
}

// NewClientWithThinking constructs a Gemini REST client with a validated thinking level.
func NewClientWithThinking(apiKey, model, thinkingLevel string) (*Client, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return nil, fmt.Errorf("GEMINI_API_KEY is empty")
	}
	m := strings.TrimSpace(model)
	if m == "" {
		m = DefaultModel
	}
	sendLevel, effLabel := NormalizeThinkingLevel(m, thinkingLevel)
	return &Client{
		apiKey:            key,
		model:             m,
		thinkingLevel:     sendLevel,
		effectiveThinking: effLabel,
		httpClient:        &http.Client{Timeout: 60 * time.Second},
		minDelay:          minDelayForModel(m),
	}, nil
}

// minDelayForModel paces calls below Free-Tier RPM limits:
// ~13.3 RPM for flash-lite (limit 15) and ~4.6 RPM for stronger models (limit 5).
func minDelayForModel(model string) time.Duration {
	if strings.Contains(strings.ToLower(model), "flash-lite") {
		return 4500 * time.Millisecond
	}
	return 13 * time.Second
}

// Model returns the raw Gemini model ID.
func (c *Client) Model() string {
	return c.model
}

// ThinkingLevel returns the effective lowercase thinking level label (or "" if not applicable).
func (c *Client) ThinkingLevel() string {
	return c.effectiveThinking
}

// DisplayModel returns the model identifier annotated with its effective thinking level
// (e.g. "gemini-3.5-flash-lite@high").
func (c *Client) DisplayModel() string {
	return FormatModelWithThinking(c.model, c.effectiveThinking)
}

type geminiRequest struct {
	SystemInstruction *geminiContent  `json:"systemInstruction,omitempty"`
	Contents          []geminiContent `json:"contents"`
	GenerationConfig  geminiGenConfig `json:"generationConfig"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text string `json:"text"`
}

type geminiThinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

type geminiGenConfig struct {
	ResponseMimeType string                `json:"responseMimeType"`
	ResponseSchema   map[string]any        `json:"responseSchema"`
	ThinkingConfig   *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// AnalyzeCompany requests structured qualitative signals from Gemini.
func (c *Client) AnalyzeCompany(ctx context.Context, in CompanyInput) (*Signal, error) {
	genCfg := geminiGenConfig{
		ResponseMimeType: "application/json",
		ResponseSchema:   signalSchema(),
	}
	if c.thinkingLevel != "" {
		genCfg.ThinkingConfig = &geminiThinkingConfig{ThinkingLevel: c.thinkingLevel}
	}

	reqPayload := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{Text: systemPrompt}},
		},
		Contents: []geminiContent{
			{
				Role:  "user",
				Parts: []geminiPart{{Text: buildPrompt(in)}},
			},
		},
		// Intentionally omit temperature, topP, topK, and penalties (not supported on gemini-3.5-flash-lite).
		GenerationConfig: genCfg,
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("marshal Gemini request: %w", err)
	}

	url := fmt.Sprintf(endpointFmt, c.model)
	respBytes, err := c.postWithRetry(ctx, url, body)
	if err != nil {
		return nil, err
	}

	var gResp geminiResponse
	if err := json.Unmarshal(respBytes, &gResp); err != nil {
		return nil, fmt.Errorf("decode Gemini response: %w", err)
	}
	if gResp.Error != nil {
		return nil, fmt.Errorf("Gemini API error %d: %s", gResp.Error.Code, gResp.Error.Message)
	}
	if len(gResp.Candidates) == 0 || len(gResp.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("Gemini returned no candidates for %s", in.Company.Ticker)
	}

	rawJSON := strings.TrimSpace(gResp.Candidates[0].Content.Parts[0].Text)
	var sig Signal
	if err := json.Unmarshal([]byte(rawJSON), &sig); err != nil {
		return nil, fmt.Errorf("parse Gemini JSON signal for %s: %w", in.Company.Ticker, err)
	}

	sig.CatalystScore = clampScore(sig.CatalystScore)
	sig.SentimentScore = clampScore(sig.SentimentScore)
	sig.MacroFitScore = clampScore(sig.MacroFitScore)
	return &sig, nil
}

func (c *Client) waitTurn(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.minDelay > 0 && !c.lastReq.IsZero() {
		if wait := time.Until(c.lastReq.Add(c.minDelay)); wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	c.lastReq = time.Now()
	return nil
}

func (c *Client) postWithRetry(ctx context.Context, url string, body []byte) ([]byte, error) {
	const maxAttempts = 4
	backoff := 2 * time.Second
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := c.waitTurn(ctx); err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", c.apiKey)

		wait := backoff
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("call Gemini API: %w", err)
		} else {
			respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxLLMRespBytes))
			resp.Body.Close()
			if readErr != nil {
				lastErr = fmt.Errorf("read Gemini response: %w", readErr)
			} else if resp.StatusCode == http.StatusOK {
				return respBytes, nil
			} else {
				snippet := strings.TrimSpace(string(respBytes))
				if len(snippet) > 1200 {
					snippet = snippet[:1200]
				}
				lastErr = fmt.Errorf("Gemini HTTP %d: %s", resp.StatusCode, snippet)

				if !isRetryableStatus(resp.StatusCode) || isHardQuotaError(snippet) {
					return nil, lastErr
				}
				if d := parseRetryDelay(snippet); d > 0 {
					wait = d
				}
			}
		}

		if attempt == maxAttempts {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
	}

	return nil, lastErr
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isHardQuotaError(body string) bool {
	return strings.Contains(body, "limit: 0") || strings.Contains(body, "PerDay")
}

func parseRetryDelay(body string) time.Duration {
	m := reRetryDelay.FindStringSubmatch(body)
	if len(m) < 2 {
		return 0
	}
	secs, err := strconv.ParseFloat(m[1], 64)
	if err != nil || secs <= 0 {
		return 0
	}
	if secs > 45 {
		secs = 45
	}
	return time.Duration(secs*float64(time.Second)) + time.Second
}

func horizonText(days int) string {
	switch days {
	case 1:
		return "1-day (next trading session)"
	case 2:
		return "2-day (2 calendar days)"
	case 3:
		return "3-day (3 calendar days)"
	case 4:
		return "4-day (4 calendar days)"
	case 7:
		return "1-week (7 calendar days)"
	case 14:
		return "2-week (14 calendar days)"
	case 56:
		return "8-week (56 calendar days)"
	default:
		return "4-week (28 calendar days)"
	}
}

func buildPrompt(in CompanyInput) string {
	hText := horizonText(in.HorizonDays)

	var b strings.Builder
	fmt.Fprintf(&b, "Analysis Date: %s\n", in.AsOfDate)
	fmt.Fprintf(&b, "Target Forecast Horizon: %s\n", hText)
	fmt.Fprintf(&b, "Company: %s (%s | %s) | Sector: %s | Theme: %s\n",
		in.Company.Name, in.Company.Ticker, in.Company.Exchange, in.Company.Sector, in.Company.Theme)

	if strings.TrimSpace(in.MacroNote) != "" {
		fmt.Fprintf(&b, "Macro & Market Context: %s\n", strings.TrimSpace(in.MacroNote))
	} else {
		b.WriteString("Macro & Market Context: Not specified (treat macro_fit_score near 50 unless sector exposure strongly implies risk/tailwind).\n")
	}

	if len(in.WorldNews) > 0 {
		b.WriteString("\nGlobal World & Geopolitical Headlines (conflicts, policy, trade, macro — last 7 days):\n")
		for _, doc := range in.WorldNews {
			dateStr := "recent"
			if !doc.PublishedAt.IsZero() {
				dateStr = doc.PublishedAt.Format("2006-01-02")
			}
			fmt.Fprintf(&b, "- [%s | %s] %s\n", dateStr, doc.Content, doc.Title)
		}
	}

	if in.Financials != nil {
		f := in.Financials
		fmt.Fprintf(&b, "\nLatest Single-Quarter XBRL Financials (period end %s):\n", f.PeriodEnd)
		fmt.Fprintf(&b, "- Revenue: $%.0f (YoY: %+.1f%%)\n", f.Revenue, f.RevenueYoYPct)
		fmt.Fprintf(&b, "- Operating Margin: %.1f%%\n", f.OperatingMargin)
		fmt.Fprintf(&b, "- Diluted EPS: $%.2f\n", f.DilutedEPS)
		fmt.Fprintf(&b, "- Cash & Equiv: $%.0f | Long-Term Debt: $%.0f\n", f.CashAndEquiv, f.LongTermDebt)
	} else {
		b.WriteString("\nLatest XBRL Financials: Unavailable.\n")
	}

	if in.Insider != nil {
		ins := in.Insider
		fmt.Fprintf(&b, "\nSEC Form 4 Open-Market Insider Activity (last %d days, %d XML filings parsed):\n", ins.LookbackDays, ins.FilingsScanned)
		fmt.Fprintf(&b, "- Open-Market Buys (P): %d trades by %d distinct insiders totaling $%.0f\n", ins.BuysCount, ins.DistinctBuyers, ins.BuyValueUSD)
		fmt.Fprintf(&b, "- Open-Market Sells (S): %d trades by %d distinct insiders totaling $%.0f\n", ins.SellsCount, ins.DistinctSellers, ins.SellValueUSD)
		for _, t := range ins.NotableTrades {
			fmt.Fprintf(&b, "  * %s %s (%s) code=%s shares=%.0f @ $%.2f ($%.0f)\n",
				t.TransactionDate, t.OwnerName, t.Role, t.Code, t.Shares, t.Price, t.ValueUSD)
		}
	}

	b.WriteString("\nRecent Corporate SEC Filings (10-K/10-Q/8-K):\n")
	for _, f := range in.Filings {
		items := ""
		if len(f.Items) > 0 {
			items = " items=[" + strings.Join(f.Items, ",") + "]"
		}
		fmt.Fprintf(&b, "- %s filed %s (period %s)%s\n", f.Form, f.FilingDate, f.ReportDate, items)
	}

	if strings.TrimSpace(in.Latest8KText) != "" {
		fmt.Fprintf(&b, "\nExcerpt from Most Recent 8-K:\n%s\n", in.Latest8KText)
	}

	if len(in.News) > 0 {
		b.WriteString("\nRecent Company News Headlines (last 14 days):\n")
		for _, doc := range in.News {
			dateStr := "recent"
			if !doc.PublishedAt.IsZero() {
				dateStr = doc.PublishedAt.Format("2006-01-02")
			}
			fmt.Fprintf(&b, "- [%s | %s] %s\n", dateStr, doc.Content, doc.Title)
		}
	}

	fmt.Fprintf(&b, "\nScore catalyst_score (near-term catalysts relevant to %s), sentiment_score (filing/news tone & momentum), and macro_fit_score (how well the company fits current macro, rates, and global geopolitical risks, 0-100). Provide a concise 2-3 sentence summary focused on the %s outlook, up to 3 key_drivers, and up to 3 key_risks.", hText, hText)
	return b.String()
}

func signalSchema() map[string]any {
	return map[string]any{
		"type": "OBJECT",
		"properties": map[string]any{
			"catalyst_score":  map[string]any{"type": "NUMBER", "description": "0-100 score for catalysts relevant to target horizon"},
			"sentiment_score": map[string]any{"type": "NUMBER", "description": "0-100 score for filing/news sentiment and momentum"},
			"macro_fit_score": map[string]any{"type": "NUMBER", "description": "0-100 score for fit with current macro and geopolitical environment"},
			"summary":         map[string]any{"type": "STRING", "description": "2-3 concise sentences explaining the outlook"},
			"key_drivers": map[string]any{
				"type":  "ARRAY",
				"items": map[string]any{"type": "STRING"},
			},
			"key_risks": map[string]any{
				"type":  "ARRAY",
				"items": map[string]any{"type": "STRING"},
			},
		},
		"required": []string{
			"catalyst_score",
			"sentiment_score",
			"macro_fit_score",
			"summary",
			"key_drivers",
			"key_risks",
		},
	}
}

func clampScore(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
