package collector

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	anuModernURLFmt = "https://api.quantumnumbers.anu.edu.au?length=%d&type=uint16"
	anuLegacyURLFmt = "https://qrng.anu.edu.au/API/jsonI.php?length=%d&type=uint16"
	maxQRNGBytes    = 256 << 10
)

// QRNGResult holds raw uint16 quantum random numbers and their exact source.
type QRNGResult struct {
	Source  string
	Values  []uint16
	Warning string
}

type anuQRNGResponse struct {
	Type    string          `json:"type"`
	Length  json.RawMessage `json:"length"` // AQN returns "10" (string), legacy returns 10 (int)
	Data    []uint16        `json:"data"`
	Success bool            `json:"success"`
}

// FetchQuantumUint16 fetches count uint16 values (0..65535) in a single HTTP request:
//  1. Official ANU Quantum Numbers API (if apiKey is set)
//  2. Legacy keyless ANU QRNG endpoint (being retired, limited to 1 req/min)
//  3. Local cryptographic OS RNG (crypto/rand) as an explicit fallback
func FetchQuantumUint16(ctx context.Context, count int, apiKey string) QRNGResult {
	if count < 1 {
		count = 1
	}
	if count > 1024 {
		count = 1024
	}

	client := &http.Client{Timeout: 10 * time.Second}
	var errs []string

	if key := strings.TrimSpace(apiKey); key != "" {
		url := fmt.Sprintf(anuModernURLFmt, count)
		vals, err := fetchANU(ctx, client, url, key)
		if err == nil && len(vals) >= count {
			return QRNGResult{
				Source: "ANU AQN (Australia)",
				Values: vals[:count],
			}
		}
		if err != nil {
			errs = append(errs, "ANU AQN: "+err.Error())
		}
	}

	legacyURL := fmt.Sprintf(anuLegacyURLFmt, count)
	vals, err := fetchANU(ctx, client, legacyURL, "")
	if err == nil && len(vals) >= count {
		return QRNGResult{
			Source:  "ANU Legacy (Australia)",
			Values:  vals[:count],
			Warning: strings.Join(errs, "; "),
		}
	}
	if err != nil {
		errs = append(errs, "ANU Legacy: "+err.Error())
	}

	// Explicit fallback to OS cryptographic randomness.
	fallback := make([]uint16, count)
	buf := make([]byte, count*2)
	if _, rErr := rand.Read(buf); rErr == nil {
		for i := 0; i < count; i++ {
			fallback[i] = binary.BigEndian.Uint16(buf[i*2 : i*2+2])
		}
	} else {
		errs = append(errs, "crypto/rand: "+rErr.Error())
	}
	return QRNGResult{
		Source:  "crypto/rand (fallback)",
		Values:  fallback,
		Warning: strings.Join(errs, "; "),
	}
}

func fetchANU(ctx context.Context, client *http.Client, url, apiKey string) ([]uint16, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "akcje/1.0")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxQRNGBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var parsed anuQRNGResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 120 {
			msg = msg[:120]
		}
		if strings.Contains(strings.ToLower(msg), "1 requests per minute") {
			return nil, fmt.Errorf("limit 1 req/min (odczekaj chwilę)")
		}
		return nil, fmt.Errorf("nieprawidłowy JSON: %s", msg)
	}
	if !parsed.Success {
		return nil, fmt.Errorf("ANU API zwróciło success=false")
	}
	return parsed.Data, nil
}
