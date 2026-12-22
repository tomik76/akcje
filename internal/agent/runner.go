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
	"github.com/tomik76/akcje/internal/report"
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
	WatchlistPath  string
	UserAgent      string
	APIKey         string
	Model          string
	ThinkingLevel  string
	MacroNote      string
	HorizonDays    int
	Limit          int
	FilingsPerCo   int
	Form4Days      int
	NewsMax        int
	PredictionsDir string
	ReportsDir     string
	OutPath        string
}

// RunResult holds the completed outputs of an analysis run.
type RunResult struct {
	AsOfDate         string
	DueDate          string
	HorizonDays      int
	HorizonTag       string
	HorizonLabel     string
	ModelUsed        string
	Market           models.MarketContext
	WorldNews        []models.SourceDocument
	Results          []models.AnalysisResult
	Prices           map[string]*collector.PriceSnapshot
	SavedFiles       []string
	ReviewReportPath string
}

// Run executes the full SEC + Form 4 + macro + world/company news + LLM + scoring + report pipeline.
func Run(ctx context.Context, opts Options, logFn func(string)) (*RunResult, error) {
	emit := func(format string, args ...any) {
		if logFn != nil {
			logFn(fmt.Sprintf(format, args...))
		}
	}

	normDays, hTag, hLabel := scoring.NormalizeHorizon(opts.HorizonDays)
	if opts.FilingsPerCo <= 0 {
		opts.FilingsPerCo = 5
	}
	if opts.Form4Days <= 0 {
		opts.Form4Days = 60
	}
	if opts.NewsMax < 0 {
		opts.NewsMax = 0
	}
	reportsDir := strings.TrimSpace(opts.ReportsDir)
	if reportsDir == "" && strings.TrimSpace(opts.PredictionsDir) != "" {
		reportsDir = filepath.Join(filepath.Dir(opts.PredictionsDir), "reports")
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
		llmClient, err = analyzer.NewClientWithThinking(key, opts.Model, opts.ThinkingLevel)
		if err != nil {
			return nil, err
		}
		modelUsed = llmClient.DisplayModel()
		emit("LLM aktywny: %s | Horyzont: %s (%s)", modelUsed, hLabel, hTag)
	} else {
		emit("LLM wyłączony (brak GEMINI_API_KEY) — tryb ilościowy | Horyzont: %s (%s)", hLabel, hTag)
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

	worldNews, wnErr := newsClient.FetchWorldNews(ctx, 15)
	if wnErr != nil {
		emit("ostrzeżenie (newsy ze świata): %v", wnErr)
	} else {
		emit("Wiadomości ze świata / geopolityka: załadowano %d nagłówków.", len(worldNews))
	}

	now := time.Now().UTC()
	asOf := now.Format("2006-01-02")
	runTime := now.Format("15:04:05")
	dueDate := now.AddDate(0, 0, normDays).Format("2006-01-02")

	results := make([]models.AnalysisResult, 0, len(companies))
	prices := make(map[string]*collector.PriceSnapshot, len(companies))
	newsByTicker := make(map[string][]models.SourceDocument, len(companies))
	modelByTicker := make(map[string]string, len(companies))
	predRecords := make([]storage.PredictionRecord, 0, len(companies))
	llmOK, llmFail := 0, 0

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
				newsByTicker[comp.Ticker] = headlines
				emit("  załadowano newsy spółki: %d", len(headlines))
			}
		}

		priceSnap, pErr := marketClient.FetchPriceSnapshot(ctx, comp.Ticker)
		if pErr != nil {
			emit("  ostrzeżenie (cena) %s: %v", comp.Ticker, pErr)
		} else {
			prices[comp.Ticker] = priceSnap
		}

		var sig *analyzer.Signal
		recordModel := modelUsed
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
				HorizonDays:  normDays,
				Financials:   fin,
				Insider:      insider,
				Filings:      corpFilings,
				Latest8KText: snippet8K,
				News:         headlines,
				WorldNews:    worldNews,
				MacroNote:    companyMacro,
			})
			if err != nil || sig == nil {
				llmFail++
				recordModel = "fallback:" + modelUsed
				emit("  ostrzeżenie (LLM fallback) %s: %v", comp.Ticker, err)
			} else {
				llmOK++
				emit("  LLM OK (%s)", modelUsed)
			}
		}
		modelByTicker[comp.Ticker] = recordModel

		score, forecast, summary := scoring.Evaluate(fin, insider, sig, normDays)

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

		entryPrice := 0.0
		if priceSnap != nil && priceSnap.Price > 0 {
			entryPrice = priceSnap.Price
		}
		predRecords = append(predRecords, storage.PredictionRecord{
			RunDate:      asOf,
			RunTime:      runTime,
			HorizonDays:  normDays,
			HorizonTag:   hTag,
			HorizonLabel: hLabel,
			DueDate:      dueDate,
			Ticker:       comp.Ticker,
			CompanyName:  comp.Name,
			Model:        recordModel,
			EntryPrice:   entryPrice,
			TotalScore:   score.TotalScore,
			ProbUp:       forecast.ProbUp,
			ProbDown:     forecast.ProbDown,
			Confidence:   forecast.Confidence,
			Summary:      summary,
			KeyDrivers:   forecast.KeyDrivers,
			KeyRisks:     forecast.KeyRisks,
			Sources:      sources,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score.TotalScore > results[j].Score.TotalScore
	})

	finalModelLabel := modelUsed
	if llmClient != nil {
		emit("Podsumowanie LLM: AI OK %d/%d, fallback: %d", llmOK, llmOK+llmFail, llmFail)
		if llmFail > 0 {
			finalModelLabel = fmt.Sprintf("%s (AI OK %d/%d)", modelUsed, llmOK, llmOK+llmFail)
		}
	}

	var savedFiles []string
	if dir := strings.TrimSpace(opts.PredictionsDir); dir != "" && len(predRecords) > 0 {
		paths, err := storage.SaveSeparate(dir, predRecords)
		if err != nil {
			return nil, err
		}
		savedFiles = paths
		emit("Zapisano %d osobnych plików prognoz w %s (termin oceny: %s).", len(paths), dir, dueDate)
	}

	reviewPath := ""
	if reportsDir != "" && len(results) > 0 {
		rp, rErr := report.WriteReviewReport(reportsDir, report.ReviewInput{
			AsOfDate:      asOf,
			RunTime:       runTime,
			DueDate:       dueDate,
			HorizonDays:   normDays,
			HorizonTag:    hTag,
			HorizonLabel:  hLabel,
			ModelLabel:    finalModelLabel,
			Market:        marketCtx,
			WorldNews:     worldNews,
			Results:       results,
			Prices:        prices,
			NewsByTicker:  newsByTicker,
			ModelByTicker: modelByTicker,
		})
		if rErr != nil {
			emit("ostrzeżenie (raport .md): %v", rErr)
		} else {
			reviewPath = rp
			emit("Zapisano raport do oceny AI: %s", rp)
		}
	}

	if outPath := strings.TrimSpace(opts.OutPath); outPath != "" {
		if err := writeJSONAtomic(outPath, results); err != nil {
			return nil, err
		}
		emit("Zapisano podgląd ostatniego rankingu do %s.", outPath)
	}

	return &RunResult{
		AsOfDate:         asOf,
		DueDate:          dueDate,
		HorizonDays:      normDays,
		HorizonTag:       hTag,
		HorizonLabel:     hLabel,
		ModelUsed:        finalModelLabel,
		Market:           marketCtx,
		WorldNews:        worldNews,
		Results:          results,
		Prices:           prices,
		SavedFiles:       savedFiles,
		ReviewReportPath: reviewPath,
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
