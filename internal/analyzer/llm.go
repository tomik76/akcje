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

var (
	reRetryDelay = regexp.MustCompile(`"retryDelay"\s*:\s*"(\d+(?:\.\d+)?)s"`)
	reRetryHours = regexp.MustCompile(`(?i)please retry in\s+\d+h`)
)

const systemPrompt = `You are a disciplined equity research analyst evaluating US-listed stocks for the requested time horizon (from 1 day up to 8 weeks) using SEC filings, company news, global geopolitical/conflict headlines, and macro context.
Rules:
- Base your assessment strictly on the provided SEC financials, Form 4 insider activity, filing items/text, company news, global world/geopolitical headlines, and macro indicators.
- Explicitly consider whether wars, sanctions, tariffs, export controls, energy shocks, or central bank moves affect each company's sector, supply chain, or valuation.
- Calibrate to the horizon: for 1d-2d horizons, DO NOT let historical quarterly revenue growth override immediate legislative, governance, or geopolitical shocks.
- Account for thin holiday trading sessions (e.g., Dec 24 early close, year-end) and compare news tone against the actual 4W/intraday price move (watch for sell-the-news or oversold bounces).
- If recent 8-K filings include Item 2.01 (completed acquisition) dated after the XBRL period end, treat XBRL cash and debt figures as potentially pre-deal and stale.
- STRICT: key_drivers must contain ONLY genuinely bullish/positive factors. If there are fewer than 3 or none, return 0-2 items (or []) — NEVER place bearish catalysts, selloffs, or regulatory restrictions inside key_drivers.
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
// smart 503 waiting, hard-quota detection, and batch/per-company structured JSON output.
type Client struct {
	apiKey            string
	model             string
	thinkingLevel     string
	effectiveThinking string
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
		httpClient:        &http.Client{Timeout: 120 * time.Second},
		minDelay:          minDelayForModel(m),
	}, nil
}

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

// ThinkingLevel returns the effective lowercase thinking level label (or "" if none).
func (c *Client) ThinkingLevel() string {
	return c.effectiveThinking
}

// DisplayModel returns the model ID annotated with its effective thinking level.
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

// AnalyzeCompany requests structured qualitative signals for a single issuer.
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
		GenerationConfig: genCfg,
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("marshal Gemini request: %w", err)
	}

	url := fmt.Sprintf(endpointFmt, c.model)
	respBytes, err := c.postWithRetry(ctx, c.httpClient, url, body)
	if err != nil {
		return nil, err
	}

	rawJSON, err := extractCandidateText(respBytes, in.Company.Ticker)
	if err != nil {
		return nil, err
	}
	var sig Signal
	if err := json.Unmarshal([]byte(rawJSON), &sig); err != nil {
		return nil, fmt.Errorf("parse Gemini JSON signal for %s: %w", in.Company.Ticker, err)
	}

	sig.CatalystScore = clampScore(sig.CatalystScore)
	sig.SentimentScore = clampScore(sig.SentimentScore)
	sig.MacroFitScore = clampScore(sig.MacroFitScore)
	return &sig, nil
}

type batchSignalItem struct {
	Ticker         string   `json:"ticker"`
	CatalystScore  float64  `json:"catalyst_score"`
	SentimentScore float64  `json:"sentiment_score"`
	MacroFitScore  float64  `json:"macro_fit_score"`
	Summary        string   `json:"summary"`
	KeyDrivers     []string `json:"key_drivers"`
	KeyRisks       []string `json:"key_risks"`
}

type batchResponseJSON struct {
	Signals []batchSignalItem `json:"signals"`
}

// AnalyzeBatch evaluates all companies in a single API call (1 RPD instead of N RPD),
// giving cross-company awareness and avoiding RPM bottlenecks.
func (c *Client) AnalyzeBatch(ctx context.Context, inputs []CompanyInput, asOfDate string, horizonDays int, globalMacro string, worldNews []models.SourceDocument) (map[string]*Signal, error) {
	if len(inputs) == 0 {
		return map[string]*Signal{}, nil
	}

	genCfg := geminiGenConfig{
		ResponseMimeType: "application/json",
		ResponseSchema:   batchSignalSchema(),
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
				Parts: []geminiPart{{Text: buildBatchPrompt(inputs, asOfDate, horizonDays, globalMacro, worldNews)}},
			},
		},
		GenerationConfig: genCfg,
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("marshal batch Gemini request: %w", err)
	}

	batchClient := &http.Client{Timeout: 180 * time.Second}
	url := fmt.Sprintf(endpointFmt, c.model)
	respBytes, err := c.postWithRetry(ctx, batchClient, url, body)
	if err != nil {
		return nil, err
	}

	rawJSON, err := extractCandidateText(respBytes, "BATCH")
	if err != nil {
		return nil, err
	}

	var parsed batchResponseJSON
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil, fmt.Errorf("parse Gemini batch JSON: %w", err)
	}
	if len(parsed.Signals) == 0 {
		return nil, fmt.Errorf("Gemini batch returned zero signals")
	}

	out := make(map[string]*Signal, len(parsed.Signals))
	for _, item := range parsed.Signals {
		t := strings.ToUpper(strings.TrimSpace(item.Ticker))
		if t == "" {
			continue
		}
		out[t] = &Signal{
			CatalystScore:  clampScore(item.CatalystScore),
			SentimentScore: clampScore(item.SentimentScore),
			MacroFitScore:  clampScore(item.MacroFitScore),
			Summary:        strings.TrimSpace(item.Summary),
			KeyDrivers:     item.KeyDrivers,
			KeyRisks:       item.KeyRisks,
		}
	}
	return out, nil
}

func extractCandidateText(respBytes []byte, label string) (string, error) {
	var gResp geminiResponse
	if err := json.Unmarshal(respBytes, &gResp); err != nil {
		return "", fmt.Errorf("decode Gemini response: %w", err)
	}
	if gResp.Error != nil {
		return "", fmt.Errorf("Gemini API error %d: %s", gResp.Error.Code, gResp.Error.Message)
	}
	if len(gResp.Candidates) == 0 || len(gResp.Candidates[0].Content.Parts) == 0 {
		return "", fmt.Errorf("Gemini returned no candidates for %s", label)
	}
	return strings.TrimSpace(gResp.Candidates[0].Content.Parts[0].Text), nil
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

// postWithRetry sends at most 2 attempts (1 initial + 1 retry) to protect RPD limits.
// On transient 503/5xx spikes it waits 35s so the server spike actually clears.
func (c *Client) postWithRetry(ctx context.Context, httpClient *http.Client, url string, body []byte) ([]byte, error) {
	const maxAttempts = 2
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

		wait := 35 * time.Second
		resp, err := httpClient.Do(req)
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
				} else if resp.StatusCode == http.StatusTooManyRequests {
					wait = 20 * time.Second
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
	low := strings.ToLower(body)
	return strings.Contains(low, "limit: 0") ||
		strings.Contains(low, "perday") ||
		strings.Contains(low, "per day") ||
		reRetryHours.MatchString(body)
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
	if secs > 50 {
		secs = 50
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
	if strings.TrimSpace(in.MacroNote) != "" {
		fmt.Fprintf(&b, "Macro & Market Context: %s\n", strings.TrimSpace(in.MacroNote))
	} else {
		b.WriteString("Macro & Market Context: Not specified (treat macro_fit_score near 50 unless sector exposure strongly implies risk/tailwind).\n")
	}

	writeWorldNewsBlock(&b, in.WorldNews)
	writeCompanyBlock(&b, in, 3500)

	fmt.Fprintf(&b, "\nReturn catalyst_score, sentiment_score, macro_fit_score (0-100), a concise 2-3 sentence summary focused on the %s outlook, ONLY genuinely positive key_drivers (0-3 items; empty if none), and up to 3 key_risks.", hText)
	return b.String()
}

func buildBatchPrompt(inputs []CompanyInput, asOfDate string, horizonDays int, globalMacro string, worldNews []models.SourceDocument) string {
	hText := horizonText(horizonDays)

	var b strings.Builder
	fmt.Fprintf(&b, "Analysis Date: %s\n", asOfDate)
	fmt.Fprintf(&b, "Target Forecast Horizon: %s\n", hText)
	fmt.Fprintf(&b, "Total Companies in Batch: %d\n", len(inputs))
	if strings.TrimSpace(globalMacro) != "" {
		fmt.Fprintf(&b, "Global Macro & Market Context: %s\n", strings.TrimSpace(globalMacro))
	}
	writeWorldNewsBlock(&b, worldNews)

	b.WriteString("\n=== COMPANIES TO EVALUATE (evaluate ALL tickers consistently against each other) ===\n")
	for _, in := range inputs {
		b.WriteString("\n")
		writeCompanyBlock(&b, in, 1800)
	}

	fmt.Fprintf(&b, "\nReturn JSON with `signals` containing EXACTLY ONE entry per ticker (%d entries total). Score catalyst_score, sentiment_score, macro_fit_score (0-100) for the %s horizon, give a concise 2-3 sentence summary, ONLY genuinely positive key_drivers (0-3 items; empty if none), and up to 3 key_risks.", len(inputs), hText)
	return b.String()
}

func writeWorldNewsBlock(b *strings.Builder, worldNews []models.SourceDocument) {
	if len(worldNews) == 0 {
		return
	}
	b.WriteString("\nGlobal World & Geopolitical Headlines (conflicts, policy, trade, macro — last 7 days):\n")
	for _, doc := range worldNews {
		dateStr := "recent"
		if !doc.PublishedAt.IsZero() {
			dateStr = doc.PublishedAt.Format("2006-01-02")
		}
		fmt.Fprintf(b, "- [%s | %s] %s\n", dateStr, doc.Content, doc.Title)
	}
}

func writeCompanyBlock(b *strings.Builder, in CompanyInput, max8K int) {
	fmt.Fprintf(b, "--- %s: %s (%s | Sector: %s | Theme: %s) ---\n",
		in.Company.Ticker, in.Company.Name, in.Company.Exchange, in.Company.Sector, in.Company.Theme)

	if strings.TrimSpace(in.MacroNote) != "" {
		fmt.Fprintf(b, "Price/Context: %s\n", strings.TrimSpace(in.MacroNote))
	}
	if in.Financials != nil {
		f := in.Financials
		fmt.Fprintf(b, "XBRL (period end %s): Revenue=$%.0f (YoY: %+.1f%%) | OpMargin=%.1f%% | EPS=$%.2f | Cash=$%.0f | LT Debt=$%.0f\n",
			f.PeriodEnd, f.Revenue, f.RevenueYoYPct, f.OperatingMargin, f.DilutedEPS, f.CashAndEquiv, f.LongTermDebt)
	} else {
		b.WriteString("XBRL: Unavailable.\n")
	}
	if in.Insider != nil {
		ins := in.Insider
		fmt.Fprintf(b, "Form 4 (%dd, %d XML): Buys=%d (%d insiders, $%.0f) | Sells=%d (%d insiders, $%.0f)\n",
			ins.LookbackDays, ins.FilingsScanned, ins.BuysCount, ins.DistinctBuyers, ins.BuyValueUSD, ins.SellsCount, ins.DistinctSellers, ins.SellValueUSD)
		for _, t := range ins.NotableTrades {
			fmt.Fprintf(b, "  * %s %s (%s) %s %.0f @ $%.2f ($%.0f)\n",
				t.TransactionDate, t.OwnerName, t.Role, t.Code, t.Shares, t.Price, t.ValueUSD)
		}
	}
	if len(in.Filings) > 0 {
		b.WriteString("SEC Filings: ")
		var parts []string
		for _, f := range in.Filings {
			items := ""
			if len(f.Items) > 0 {
				items = "[" + strings.Join(f.Items, ",") + "]"
			}
			parts = append(parts, fmt.Sprintf("%s %s%s", f.Form, f.FilingDate, items))
		}
		b.WriteString(strings.Join(parts, "; ") + "\n")
	}
	if txt := strings.TrimSpace(in.Latest8KText); txt != "" {
		runes := []rune(txt)
		if max8K > 0 && len(runes) > max8K {
			txt = string(runes[:max8K])
		}
		fmt.Fprintf(b, "Latest 8-K Excerpt: %s\n", txt)
	}
	if len(in.News) > 0 {
		b.WriteString("Company News (14d):\n")
		for _, doc := range in.News {
			dateStr := "recent"
			if !doc.PublishedAt.IsZero() {
				dateStr = doc.PublishedAt.Format("2006-01-02")
			}
			fmt.Fprintf(b, "  - [%s | %s] %s\n", dateStr, doc.Content, doc.Title)
		}
	}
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
				"type":        "ARRAY",
				"description": "ONLY genuinely positive/bullish drivers; empty array if none",
				"items":       map[string]any{"type": "STRING"},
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

func batchSignalSchema() map[string]any {
	return map[string]any{
		"type": "OBJECT",
		"properties": map[string]any{
			"signals": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"ticker":          map[string]any{"type": "STRING"},
						"catalyst_score":  map[string]any{"type": "NUMBER"},
						"sentiment_score": map[string]any{"type": "NUMBER"},
						"macro_fit_score": map[string]any{"type": "NUMBER"},
						"summary":         map[string]any{"type": "STRING"},
						"key_drivers": map[string]any{
							"type":        "ARRAY",
							"description": "ONLY genuinely positive/bullish drivers; empty array if none",
							"items":       map[string]any{"type": "STRING"},
						},
						"key_risks": map[string]any{
							"type":  "ARRAY",
							"items": map[string]any{"type": "STRING"},
						},
					},
					"required": []string{
						"ticker",
						"catalyst_score",
						"sentiment_score",
						"macro_fit_score",
						"summary",
						"key_drivers",
						"key_risks",
					},
				},
			},
		},
		"required": []string{"signals"},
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
