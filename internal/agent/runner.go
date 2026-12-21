package agent

import (
	"context"
	"encoding/json"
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
	"github.com/tomik76/akcje/internal/storage"
	"github.com/tomik76/akcje/internal/watchlist"
)

var (
	corpForms = []string{"10-K", "10-Q", "8-K"}
	form4Only = []string{"4"}
)

// Options configures a single analysis run.
type Options struct {
	WatchlistPath string
	UserAgent     string
	APIKey        string
	Model         string
	MacroNote     string
	Limit         int
	FilingsPerCo  int
	Form4Days     int
	NewsMax       int
	LedgerPath    string
	OutPath       string
}

// RunResult holds the completed outputs of an analysis run.
type RunResult struct {
	AsOfDate    string
	DueDate     string
	ModelUsed   string
	Market      models.MarketContext
	Results     []models.AnalysisResult
	Prices      map[string]*collector.PriceSnapshot
	LoggedCount int
}

// Run executes the full SEC + Form 4 + macro + news + LLM + scoring + ledger pipeline.
func Run(ctx context.Context, opts Options, logFn func(string)) (*RunResult, error) {
	emit := func(format string, args ...any) {
		if logFn != nil {
			logFn(fmt.Sprintf(format, args...))
		}
	}

	if opts.FilingsPerCo <= 0 {
		opts.FilingsPerCo = 5
	}
	if opts.Form4Days <= 0 {
		opts.Form4Days = 60
	}
	if opts.NewsMax < 0 {
		opts.NewsMax = 0
	}

	companies, err := watchlist.Load(opts.WatchlistPath)
	if err != nil {
		return nil, err
	}
	if opts.Limit > 0 && opts.Limit < len(companies) {
		companies = companies[:opts.Limit]
	}

	edgar, err := collector.NewEDGARClient(opts.UserAgent)
	if err != nil {
		return nil, err
	}
	marketClient := collector.NewMarketClient()
	newsClient := collector.NewNewsClient()

	var llmClient *analyzer.Client
	modelUsed := "quant-only"
	if key := strings.TrimSpace(opts.APIKey); key != "" {
		llmClient, err = analyzer.NewClient(key, opts.Model)
		if err != nil {
			return nil, err
		}
		modelUsed = llmClient.Model()
		emit("LLM aktywny: %s", modelUsed)
	} else {
		emit("LLM wyłączony (brak GEMINI_API_KEY) — tryb ilościowy.")
	}

	marketCtx, mErr := marketClient.FetchMacro(ctx)
	if mErr != nil {
		emit("ostrzeżenie makro: %v", mErr)
	}
	combinedMacro := marketCtx.MacroSummary
	if extra := strings.TrimSpace(opts.MacroNote); extra != "" {
		if combinedMacro != "" {
			combinedMacro += " | Note: " + extra
		} else {
			combinedMacro = extra
		}
	}
	marketCtx.MacroSummary = combinedMacro
	if combinedMacro != "" {
		emit("Makro: %s", combinedMacro)
	}

	asOf := time.Now().UTC().Format("2006-01-02")
	dueDate := time.Now().UTC().AddDate(0, 0, 28).Format("2006-01-02")
	results := make([]models.AnalysisResult, 0, len(companies))
	prices := make(map[string]*collector.PriceSnapshot, len(companies))
	ledgerEntries := make([]storage.PredictionRecord, 0, len(companies))

	for idx, comp := range companies {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		emit("[%d/%d] Skanuję %s (%s)...", idx+1, len(companies), comp.Ticker, comp.Name)

		corpFilings, err := edgar.FetchRecentFilings(ctx, comp, corpForms, opts.FilingsPerCo)
		if err != nil {
			emit("  ostrzeżenie (10-K/10-Q/8-K) %s: %v", comp.Ticker, err)
			continue
		}

		f4Filings, f4Err := edgar.FetchRecentFilings(ctx, comp, form4Only, 15)
		var insider *models.InsiderSummary
		if f4Err != nil {
			emit("  ostrzeżenie (lista Form 4) %s: %v", comp.Ticker, f4Err)
		} else {
			insider, err = edgar.FetchForm4Summary(ctx, f4Filings, opts.Form4Days)
			if err != nil {
				emit("  ostrzeżenie (XML Form 4) %s: %v", comp.Ticker, err)
			}
		}

		fin, finErr := edgar.FetchLatestFinancials(ctx, comp)
		if finErr != nil {
			emit("  ostrzeżenie (XBRL) %s: %v", comp.Ticker, finErr)
		}

		var headlines []models.SourceDocument
		if opts.NewsMax > 0 {
			var nErr error
			headlines, nErr = newsClient.FetchCompanyNews(ctx, comp, opts.NewsMax)
			if nErr != nil {
				emit("  ostrzeżenie (newsy) %s: %v", comp.Ticker, nErr)
			} else {
				emit("  załadowano newsy: %d", len(headlines))
			}
		}

		priceSnap, pErr := marketClient.FetchPriceSnapshot(ctx, comp.Ticker)
		if pErr != nil {
			emit("  ostrzeżenie (cena) %s: %v", comp.Ticker, pErr)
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
				News:         headlines,
				MacroNote:    companyMacro,
			})
			if err != nil {
				emit("  ostrzeżenie (LLM) %s: %v", comp.Ticker, err)
			}
		}

		score, forecast, summary := scoring.Evaluate(fin, insider, sig)

		sources := make([]string, 0, len(corpFilings)+len(headlines))
		for _, f := range corpFilings {
			sources = append(sources, f.PrimaryDocURL)
		}
		for _, h := range headlines {
			if h.URL != "" {
				sources = append(sources, h.URL)
			}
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

		if priceSnap != nil && priceSnap.Price > 0 {
			ledgerEntries = append(ledgerEntries, storage.PredictionRecord{
				RunDate:    asOf,
				DueDate:    dueDate,
				Ticker:     comp.Ticker,
				Model:      modelUsed,
				EntryPrice: priceSnap.Price,
				TotalScore: score.TotalScore,
				ProbUp:     forecast.ProbUp,
				ProbDown:   forecast.ProbDown,
				Confidence: forecast.Confidence,
			})
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score.TotalScore > results[j].Score.TotalScore
	})

	logged := 0
	if path := strings.TrimSpace(opts.LedgerPath); path != "" && len(ledgerEntries) > 0 {
		n, err := storage.Upsert(path, ledgerEntries)
		if err != nil {
			return nil, err
		}
		logged = n
		emit("Zapisano %d prognoz do %s (termin oceny: %s).", n, path, dueDate)
	}

	if outPath := strings.TrimSpace(opts.OutPath); outPath != "" {
		if err := writeJSONAtomic(outPath, results); err != nil {
			return nil, err
		}
		emit("Zapisano raport do %s.", outPath)
	}

	return &RunResult{
		AsOfDate:    asOf,
		DueDate:     dueDate,
		ModelUsed:   modelUsed,
		Market:      marketCtx,
		Results:     results,
		Prices:      prices,
		LoggedCount: logged,
	}, nil
}

func writeJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output dir %q: %w", dir, err)
		}
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal output JSON: %w", err)
	}
	data = append(data, '\n')

	tmpDir := dir
	if tmpDir == "" {
		tmpDir = "."
	}
	tmp, err := os.CreateTemp(tmpDir, ".akcje-out-*.tmp")
	if err != nil {
		return err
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
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
