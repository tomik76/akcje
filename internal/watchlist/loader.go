package watchlist

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/tomik76/akcje/internal/models"
)

type filePayload struct {
	Companies []models.Company `json:"companies"`
}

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

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}
