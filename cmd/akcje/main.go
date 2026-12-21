package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tomik76/akcje/internal/analyzer"
	"github.com/tomik76/akcje/internal/collector"
	"github.com/tomik76/akcje/internal/models"
	"github.com/tomik76/akcje/internal/scoring"
	"github.com/tomik76/akcje/internal/watchlist"
)

var (
	corpForms = []string{"10-K", "10-Q", "8-K"}
	form4Only = []string{"4"}
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	watchlistPath := flag.String("watchlist", "configs/watchlist.json", "path to JSON watchlist file")
	userAgent := flag.String("user-agent", "", "SEC EDGAR User-Agent header (or set SEC_USER_AGENT env var)")
	model := flag.String("model", "", "Gemini model ID (default: gemini-3.5-flash-lite, or GEMINI_MODEL env var)")
	macroNote := flag.String("macro", "", "optional extra macro note appended to live FRED indicators")
	limit := flag.Int("limit", 0, "max companies to scan (0 = all)")
	filingsPerCo := flag.Int("filings", 5, "number of recent 10-K/10-Q/8-K filings per company")
	form4Days := flag.Int("form4-days", 60, "lookback days for Form 4 insider XML trades")
	outPath := flag.String("out", "", "optional path to write JSON snapshot (e.g. data/latest_analysis.json)")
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
	marketClient := collector.NewMarketClient()

	var llmClient *analyzer.Client
	if apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); apiKey != "" {
		chosenModel := strings.TrimSpace(*model)
		if chosenModel == "" {
			chosenModel = strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
		}
		llmClient, err = analyzer.NewClient(apiKey, chosenModel)
		if err != nil {
			return err
		}
		fmt.Printf("LLM enabled: %s\n", llmClient.Model())
	} else {
		fmt.Println("LLM disabled (GEMINI_API_KEY not set) — running quantitative mode.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	// Fetch live macro backdrop from FRED once per run.
	marketCtx, mErr := marketClient.FetchMacro(ctx)
	if mErr != nil {
		fmt.Fprintf(os.Stderr, "warning: FRED macro error: %v\n", mErr)
	}
	combinedMacro := marketCtx.MacroSummary
	if extra := strings.TrimSpace(*macroNote); extra != "" {
		if combinedMacro != "" {
			combinedMacro += " | Note: " + extra
		} else {
			combinedMacro = extra
		}
	}
	marketCtx.MacroSummary = combinedMacro
	if combinedMacro != "" {
		fmt.Printf("Macro: %s\n", combinedMacro)
	}

	asOf := time.Now().UTC().Format("2006-01-02")
	results := make([]models.AnalysisResult, 0, len(companies))
	prices := make(map[string]*collector.PriceSnapshot, len(companies))

	for _, comp := range companies {
		fmt.Printf("\nScanning %s (%s)...\n", comp.Ticker, comp.Name)

		corpFilings, err := edgar.FetchRecentFilings(ctx, comp, corpForms, *filingsPerCo)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  warning: corporate filings error for %s: %v\n", comp.Ticker, err)
			continue
		}

		f4Filings, f4Err := edgar.FetchRecentFilings(ctx, comp, form4Only, 15)
		var insider *models.InsiderSummary
		if f4Err != nil {
			fmt.Fprintf(os.Stderr, "  warning: Form 4 list error for %s: %v\n", comp.Ticker, f4Err)
		} else {
			insider, err = edgar.FetchForm4Summary(ctx, f4Filings, *form4Days)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  warning: Form 4 XML error for %s: %v\n", comp.Ticker, err)
			}
		}

		fin, finErr := edgar.FetchLatestFinancials(ctx, comp)
		if finErr != nil {
			fmt.Fprintf(os.Stderr, "  warning: financials error for %s: %v\n", comp.Ticker, finErr)
		}

		priceSnap, pErr := marketClient.FetchPriceSnapshot(ctx, comp.Ticker)
		if pErr != nil {
			fmt.Fprintf(os.Stderr, "  warning: price fetch skipped for %s: %v\n", comp.Ticker, pErr)
		} else {
			prices[comp.Ticker] = priceSnap
		}

		var sig *analyzer.Signal
		if llmClient != nil {
			var snippet8K string
			for _, f := range corpFilings {
				if f.Form == "8-K" && f.PrimaryDocURL != "" {
					if txt, err := edgar.FetchFilingSnippet(ctx, f.PrimaryDocURL, 3500); err == nil {
						snippet8K = txt
					}
					break
				}
			}
			companyMacro := combinedMacro
			if priceSnap != nil {
				priceLine := fmt.Sprintf("Recent stock price: $%.2f (as of %s, 4W change %+.1f%%, vs 3M high %+.1f%%)",
					priceSnap.Price, priceSnap.AsOfDate, priceSnap.Return4WPct, priceSnap.DistFrom3MHighPct)
				if companyMacro != "" {
					companyMacro += " | " + priceLine
				} else {
					companyMacro = priceLine
				}
			}
			sig, err = llmClient.AnalyzeCompany(ctx, analyzer.CompanyInput{
				Company:      comp,
				AsOfDate:     asOf,
				Financials:   fin,
				Insider:      insider,
				Filings:      corpFilings,
				Latest8KText: snippet8K,
				MacroNote:    companyMacro,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "  warning: LLM analysis error for %s: %v\n", comp.Ticker, err)
			}
		}

		score, forecast, summary := scoring.Evaluate(fin, insider, sig)

		sources := make([]string, 0, len(corpFilings))
		for _, f := range corpFilings {
			sources = append(sources, f.PrimaryDocURL)
		}

		results = append(results, models.AnalysisResult{
			GeneratedAt:   time.Now().UTC(),
			Company:       comp,
			LatestFilings: corpFilings,
			Financials:    fin,
			Insider:       insider,
			Market:        marketCtx,
			Score:         score,
			Forecast:      forecast,
			Summary:       summary,
			Sources:       sources,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score.TotalScore > results[j].Score.TotalScore
	})

	fmt.Printf("\n=== AKCJE 4-WEEK RANKING (%s) ===\n", asOf)
	fmt.Printf("%-6s %-8s %-7s %-6s %-7s %-7s %-6s %-6s %-6s %-6s %-10s %-6s\n",
		"TICKER", "PRICE", "4W_CHG", "SCORE", "PROB_UP", "PROB_DN", "FUND", "INSDR", "CAT", "SENT", "NET_F4", "CONF")
	for _, r := range results {
		priceStr, chgStr := "-", "-"
		if ps := prices[r.Company.Ticker]; ps != nil {
			priceStr = fmt.Sprintf("$%.2f", ps.Price)
			chgStr = fmt.Sprintf("%+.1f%%", ps.Return4WPct)
		}
		netF4 := "$0"
		if r.Insider != nil {
			netF4 = formatUSD(r.Insider.NetValueUSD)
		}
		fmt.Printf("%-6s %-8s %-7s %5.1f  %5.1f%%  %5.1f%%  %5.1f  %5.1f  %5.1f  %5.1f  %-10s %-6s\n",
			r.Company.Ticker,
			priceStr,
			chgStr,
			r.Score.TotalScore,
			r.Forecast.ProbUp*100,
			r.Forecast.ProbDown*100,
			r.Score.Fundamentals,
			r.Score.InsiderFlow,
			r.Score.Catalysts,
			r.Score.Sentiment,
			netF4,
			r.Forecast.Confidence,
		)
	}

	for _, r := range results {
		fmt.Printf("\n--- %s (Score %.1f | Up %.1f%% / Down %.1f%% | %s conf) ---\n",
			r.Company.Ticker, r.Score.TotalScore, r.Forecast.ProbUp*100, r.Forecast.ProbDown*100, r.Forecast.Confidence)
		fmt.Printf("  %s\n", r.Summary)
		if len(r.Forecast.KeyDrivers) > 0 {
			fmt.Printf("  Drivers: %s\n", strings.Join(r.Forecast.KeyDrivers, " | "))
		}
		if len(r.Forecast.KeyRisks) > 0 {
			fmt.Printf("  Risks:   %s\n", strings.Join(r.Forecast.KeyRisks, " | "))
		}
	}

	if *outPath != "" {
		if err := writeJSON(*outPath, results); err != nil {
			return err
		}
		fmt.Printf("\nSaved %d company analyses to %s\n", len(results), *outPath)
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
	case v >= 1e3:
		return fmt.Sprintf("%s$%.0fK", sign, v/1e3)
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
