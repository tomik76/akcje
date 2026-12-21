package collector

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tomik76/akcje/internal/models"
)

const (
	fredCSVTemplate    = "https://fred.stlouisfed.org/graph/fredgraph.csv?id=%s"
	yahooChartTemplate = "https://query1.finance.yahoo.com/v8/finance/chart/%s?range=3mo&interval=1d"
	maxMarketBytes     = 5 << 20
	browserUA          = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// PriceSnapshot holds recent price momentum metrics for one ticker.
type PriceSnapshot struct {
	Price             float64
	Return4WPct       float64
	DistFrom3MHighPct float64
	AsOfDate          string
}

// MarketClient fetches free macro indicators (FRED) and equity prices (Yahoo chart JSON).
type MarketClient struct {
	httpClient *http.Client
}

// NewMarketClient creates a market-data client with sensible timeouts.
func NewMarketClient() *MarketClient {
	return &MarketClient{
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

type fredPoint struct {
	Date  string
	Value float64
}

// FetchMacro gathers the latest SP500 4-week trend, VIX, 10Y yield, and 10Y-2Y spread from FRED.
func (m *MarketClient) FetchMacro(ctx context.Context) (models.MarketContext, error) {
	mc := models.MarketContext{
		CapturedAt: time.Now().UTC(),
	}
	var parts []string
	var errs []string

	if pts, err := m.fetchFREDSeries(ctx, "SP500"); err == nil {
		last := pts[len(pts)-1]
		trend := "flat"
		ret4W := 0.0
		if len(pts) >= 22 && pts[len(pts)-22].Value > 0 {
			ret4W = ((last.Value - pts[len(pts)-22].Value) / pts[len(pts)-22].Value) * 100.0
		}
		switch {
		case ret4W > 2.0:
			trend = fmt.Sprintf("uptrend (%+.1f%% 4W)", ret4W)
		case ret4W < -2.0:
			trend = fmt.Sprintf("downtrend (%+.1f%% 4W)", ret4W)
		default:
			trend = fmt.Sprintf("sideways (%+.1f%% 4W)", ret4W)
		}
		mc.SP500Trend = trend
		parts = append(parts, fmt.Sprintf("S&P 500: %.1f [%s, as of %s]", last.Value, trend, last.Date))
	} else {
		errs = append(errs, "SP500: "+err.Error())
	}

	if pts, err := m.fetchFREDSeries(ctx, "VIXCLS"); err == nil {
		last := pts[len(pts)-1]
		mc.VIXLevel = last.Value
		parts = append(parts, fmt.Sprintf("VIX: %.2f (as of %s)", last.Value, last.Date))
	} else {
		errs = append(errs, "VIXCLS: "+err.Error())
	}

	if pts, err := m.fetchFREDSeries(ctx, "DGS10"); err == nil {
		last := pts[len(pts)-1]
		mc.TenYearYield = last.Value
		parts = append(parts, fmt.Sprintf("10Y Yield: %.2f%% (as of %s)", last.Value, last.Date))
	} else {
		errs = append(errs, "DGS10: "+err.Error())
	}

	if pts, err := m.fetchFREDSeries(ctx, "T10Y2Y"); err == nil {
		last := pts[len(pts)-1]
		parts = append(parts, fmt.Sprintf("10Y-2Y Spread: %+.2f%% (as of %s)", last.Value, last.Date))
	} else {
		errs = append(errs, "T10Y2Y: "+err.Error())
	}

	mc.MacroSummary = strings.Join(parts, " | ")
	if len(parts) == 0 && len(errs) > 0 {
		return mc, fmt.Errorf("all FRED series failed: %s", strings.Join(errs, "; "))
	}
	return mc, nil
}

func (m *MarketClient) fetchFREDSeries(ctx context.Context, seriesID string) ([]fredPoint, error) {
	url := fmt.Sprintf(fredCSVTemplate, seriesID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "akcje/0.2")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMarketBytes))
	if err != nil {
		return nil, err
	}

	reader := csv.NewReader(strings.NewReader(string(data)))
	// Skip header row.
	if _, err := reader.Read(); err != nil {
		return nil, err
	}

	var pts []fredPoint
	for {
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil || len(rec) < 2 {
			continue
		}
		valStr := strings.TrimSpace(rec[1])
		if valStr == "" || valStr == "." {
			continue
		}
		val, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}
		pts = append(pts, fredPoint{
			Date:  strings.TrimSpace(rec[0]),
			Value: val,
		})
	}
	if len(pts) == 0 {
		return nil, fmt.Errorf("no valid rows in FRED %s", seriesID)
	}
	return pts, nil
}

type yahooChartResp struct {
	Chart struct {
		Result []struct {
			Meta struct {
				RegularMarketPrice float64 `json:"regularMarketPrice"`
			} `json:"meta"`
			Timestamp  []int64 `json:"timestamp"`
			Indicators struct {
				Quote []struct {
					Close []*float64 `json:"close"`
				} `json:"quote"`
			} `json:"indicators"`
		} `json:"result"`
	} `json:"chart"`
}

// FetchPriceSnapshot fetches 3 months of daily closes to calculate 4-week return
// and drawdown from the 3-month high.
func (m *MarketClient) FetchPriceSnapshot(ctx context.Context, ticker string) (*PriceSnapshot, error) {
	url := fmt.Sprintf(yahooChartTemplate, ticker)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "application/json")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Yahoo HTTP %d for %s", resp.StatusCode, ticker)
	}

	var parsed yahooChartResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMarketBytes)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode Yahoo chart for %s: %w", ticker, err)
	}
	if len(parsed.Chart.Result) == 0 || len(parsed.Chart.Result[0].Indicators.Quote) == 0 {
		return nil, fmt.Errorf("empty chart data for %s", ticker)
	}

	res := parsed.Chart.Result[0]
	rawCloses := res.Indicators.Quote[0].Close

	var closes []float64
	var lastTS int64
	for i, c := range rawCloses {
		if c == nil || *c <= 0 {
			continue
		}
		closes = append(closes, *c)
		if i < len(res.Timestamp) {
			lastTS = res.Timestamp[i]
		}
	}
	if len(closes) == 0 {
		return nil, fmt.Errorf("no valid closes for %s", ticker)
	}

	curPrice := res.Meta.RegularMarketPrice
	if curPrice <= 0 {
		curPrice = closes[len(closes)-1]
	}

	idx4W := len(closes) - 21
	if idx4W < 0 {
		idx4W = 0
	}
	ret4W := 0.0
	if closes[idx4W] > 0 {
		ret4W = ((curPrice - closes[idx4W]) / closes[idx4W]) * 100.0
	}

	high3M := curPrice
	for _, c := range closes {
		if c > high3M {
			high3M = c
		}
	}
	distHigh := 0.0
	if high3M > 0 {
		distHigh = ((curPrice - high3M) / high3M) * 100.0
	}

	asOf := ""
	if lastTS > 0 {
		asOf = time.Unix(lastTS, 0).UTC().Format("2006-01-02")
	}

	return &PriceSnapshot{
		Price:             curPrice,
		Return4WPct:       ret4W,
		DistFrom3MHighPct: distHigh,
		AsOfDate:          asOf,
	}, nil
}

// FetchCloseOnOrAfter fetches the first valid closing price on or after targetDate (YYYY-MM-DD).
func (m *MarketClient) FetchCloseOnOrAfter(ctx context.Context, ticker, targetDate string) (float64, string, error) {
	start, err := time.Parse("2006-01-02", targetDate)
	if err != nil {
		return 0, "", fmt.Errorf("invalid target date %q: %w", targetDate, err)
	}
	period1 := start.UTC().Unix()
	period2 := start.UTC().AddDate(0, 0, 10).Unix()

	url := fmt.Sprintf("https://query1.finance.yahoo.com/v8/finance/chart/%s?period1=%d&period2=%d&interval=1d", ticker, period1, period2)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "application/json")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("Yahoo HTTP %d for %s", resp.StatusCode, ticker)
	}

	var parsed yahooChartResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMarketBytes)).Decode(&parsed); err != nil {
		return 0, "", err
	}
	if len(parsed.Chart.Result) == 0 || len(parsed.Chart.Result[0].Indicators.Quote) == 0 {
		return 0, "", fmt.Errorf("empty chart data for %s", ticker)
	}

	res := parsed.Chart.Result[0]
	rawCloses := res.Indicators.Quote[0].Close
	for i, c := range rawCloses {
		if c == nil || *c <= 0 || i >= len(res.Timestamp) {
			continue
		}
		d := time.Unix(res.Timestamp[i], 0).UTC().Format("2006-01-02")
		if d >= targetDate {
			return *c, d, nil
		}
	}

	return 0, "", fmt.Errorf("no closing price found for %s on/after %s", ticker, targetDate)
}
