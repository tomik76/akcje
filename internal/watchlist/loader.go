package watchlist

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tomik76/akcje/internal/models"
)

const (
	secTickersURL      = "https://www.sec.gov/files/company_tickers.json"
	maxTickersMapBytes = 10 << 20
)

type filePayload struct {
	Companies []models.Company `json:"companies"`
}

var (
	secCacheMu sync.Mutex
	secCache   map[string]models.Company
)

// Load reads and validates the JSON watchlist file.
func Load(path string) ([]models.Company, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read watchlist %q: %w", path, err)
	}

	var payload filePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("parse watchlist %q: %w", path, err)
	}
	if len(payload.Companies) == 0 {
		return nil, fmt.Errorf("watchlist %q contains no companies", path)
	}

	out := make([]models.Company, 0, len(payload.Companies))
	for i, c := range payload.Companies {
		c.Ticker = strings.ToUpper(strings.TrimSpace(c.Ticker))
		c.CIK = strings.TrimSpace(c.CIK)

		if c.Ticker == "" {
			return nil, fmt.Errorf("watchlist entry %d: empty ticker", i)
		}
		if c.CIK == "" {
			return nil, fmt.Errorf("watchlist entry %s: empty CIK", c.Ticker)
		}
		if !isDigits(c.CIK) {
			return nil, fmt.Errorf("watchlist entry %s: CIK %q must contain digits only", c.Ticker, c.CIK)
		}
		if len(c.CIK) > 10 {
			return nil, fmt.Errorf("watchlist entry %s: CIK %q exceeds 10 digits", c.Ticker, c.CIK)
		}
		c.CIK = strings.Repeat("0", 10-len(c.CIK)) + c.CIK
		out = append(out, c)
	}

	return out, nil
}

// Save writes the watchlist atomically as formatted JSON.
func Save(path string, companies []models.Company) error {
	if len(companies) == 0 {
		return fmt.Errorf("watchlist cannot be empty")
	}

	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create watchlist dir %q: %w", dir, err)
		}
	}

	data, err := json.MarshalIndent(filePayload{Companies: companies}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal watchlist: %w", err)
	}
	data = append(data, '\n')

	tmpDir := dir
	if tmpDir == "" {
		tmpDir = "."
	}
	tmp, err := os.CreateTemp(tmpDir, ".watchlist-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp watchlist: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp watchlist: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp watchlist: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace watchlist %q: %w", path, err)
	}
	cleanup = false
	return nil
}

// LookupSECCIK resolves a US stock ticker to its 10-digit CIK and official company name
// using SEC's company_tickers.json (cached in memory for the lifetime of the process).
func LookupSECCIK(ctx context.Context, userAgent, ticker string) (models.Company, error) {
	t := strings.ToUpper(strings.TrimSpace(ticker))
	if t == "" {
		return models.Company{}, fmt.Errorf("ticker is empty")
	}

	secCacheMu.Lock()
	if secCache != nil {
		comp, ok := secCache[t]
		secCacheMu.Unlock()
		if !ok {
			return models.Company{}, fmt.Errorf("nie znaleziono tickera %s w bazie SEC", t)
		}
		return comp, nil
	}
	secCacheMu.Unlock()

	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		return models.Company{}, fmt.Errorf("ustaw zmienną środowiskową SEC_USER_AGENT, aby automatycznie wyszukać CIK w SEC")
	}

	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, secTickersURL, nil)
	if err != nil {
		return models.Company{}, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return models.Company{}, fmt.Errorf("fetch SEC tickers: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return models.Company{}, fmt.Errorf("SEC tickers HTTP %d", resp.StatusCode)
	}

	var raw map[string]struct {
		CIKStr int64  `json:"cik_str"`
		Ticker string `json:"ticker"`
		Title  string `json:"title"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTickersMapBytes)).Decode(&raw); err != nil {
		return models.Company{}, fmt.Errorf("decode SEC tickers: %w", err)
	}

	loaded := make(map[string]models.Company, len(raw))
	for _, entry := range raw {
		sym := strings.ToUpper(strings.TrimSpace(entry.Ticker))
		if sym == "" || entry.CIKStr <= 0 {
			continue
		}
		loaded[sym] = models.Company{
			Ticker: sym,
			Name:   strings.TrimSpace(entry.Title),
			CIK:    fmt.Sprintf("%010d", entry.CIKStr),
		}
	}

	secCacheMu.Lock()
	secCache = loaded
	comp, ok := secCache[t]
	secCacheMu.Unlock()

	if !ok {
		return models.Company{}, fmt.Errorf("nie znaleziono tickera %s w bazie SEC", t)
	}
	return comp, nil
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}
