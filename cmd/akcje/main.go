package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tomik76/akcje/internal/collector"
	"github.com/tomik76/akcje/internal/models"
	"github.com/tomik76/akcje/internal/watchlist"
)

var defaultForms = []string{"10-K", "10-Q", "8-K", "4"}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	watchlistPath := flag.String("watchlist", "configs/watchlist.json", "path to JSON watchlist file")
	userAgent := flag.String("user-agent", "", "SEC EDGAR User-Agent header (or set SEC_USER_AGENT env var)")
	limit := flag.Int("limit", 0, "max companies to scan (0 = all)")
	filingsPerCo := flag.Int("filings", 5, "number of recent filings to display per company")
	outPath := flag.String("out", "", "optional path to write JSON snapshot (e.g. data/sec_snapshot.json)")
	flag.Parse()

	ua := strings.TrimSpace(*userAgent)
	if ua == "" {
		ua = strings.TrimSpace(os.Getenv("SEC_USER_AGENT"))
	}

	companies, err := watchlist.Load(*watchlistPath)
	if err != nil {
		return err
	}
	if *limit > 0 && *limit < len(companies) {
		companies = companies[:*limit]
	}

	edgar, err := collector.NewEDGARClient(ua)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	results := make([]models.AnalysisResult, 0, len(companies))

	for _, comp := range companies {
		fmt.Printf("\n=== %s (%s | %s | CIK %s) ===\n", comp.Ticker, comp.Name, comp.Exchange, comp.CIK)

		filings, err := edgar.FetchRecentFilings(ctx, comp, defaultForms, *filingsPerCo)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  warning: filings error for %s: %v\n", comp.Ticker, err)
			continue
		}

		fin, finErr := edgar.FetchLatestFinancials(ctx, comp)
		if finErr != nil {
			fmt.Fprintf(os.Stderr, "  warning: financials error for %s: %v\n", comp.Ticker, finErr)
		}

		if fin != nil {
			fmt.Printf("  Quarter End: %s | Rev: %s (YoY: %+.1f%%) | OpMargin: %.1f%% | EPS: $%.2f | Cash: %s | Debt: %s\n",
				fin.PeriodEnd,
				formatUSD(fin.Revenue),
				fin.RevenueYoYPct,
				fin.OperatingMargin,
				fin.DilutedEPS,
				formatUSD(fin.CashAndEquiv),
				formatUSD(fin.LongTermDebt),
			)
		}

		sources := make([]string, 0, len(filings))
		for _, f := range filings {
			itemInfo := ""
			if len(f.Items) > 0 {
				itemInfo = " [items: " + strings.Join(f.Items, ",") + "]"
			}
			fmt.Printf("  %-5s filed %s%s -> %s\n", f.Form, f.FilingDate, itemInfo, f.PrimaryDocURL)
			sources = append(sources, f.PrimaryDocURL)
		}

		results = append(results, models.AnalysisResult{
			GeneratedAt:   time.Now().UTC(),
			Company:       comp,
			LatestFilings: filings,
			Financials:    fin,
			Sources:       sources,
		})
	}

	if *outPath != "" {
		if err := writeJSON(*outPath, results); err != nil {
			return err
		}
		fmt.Printf("\nSaved %d company snapshots to %s\n", len(results), *outPath)
	}

	return nil
}

func formatUSD(v float64) string {
	sign := ""
	if v < 0 {
		sign = "-"
		v = -v
	}
	switch {
	case v >= 1e9:
		return fmt.Sprintf("%s$%.2fB", sign, v/1e9)
	case v >= 1e6:
		return fmt.Sprintf("%s$%.1fM", sign, v/1e6)
	default:
		return fmt.Sprintf("%s$%.0f", sign, v)
	}
}

func writeJSON(path string, v any) error {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output dir %q: %w", dir, err)
		}
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal output JSON: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write output %q: %w", path, err)
	}
	return nil
}
