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

// PromptFallbackFn asks the user whether to retry using the next model in the fallback chain.
type PromptFallbackFn func(ctx context.Context, failedModel, errMsg, nextDisplayModel string) bool

// Options configures a single analysis run.
type Options struct {
	WatchlistPath  string
	UserAgent      string
	APIKey         string
	Model          string
	ThinkingLevel  string
	BatchMode      bool
	MacroNote      string
	HorizonDays    int
	Limit          int
	FilingsPerCo   int
	Form4Days      int
	NewsMax        int
	PredictionsDir string
	ReportsDir     string
	OutPath        string
	PromptFallback PromptFallbackFn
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

type gatheredCompany struct {
	comp      models.Company
	filings   []models.SECFiling
	insider   *models.InsiderSummary
	fin       *models.FinancialSnapshot
	headlines []models.SourceDocument
	priceSnap *collector.PriceSnapshot
	snippet8K string
	priceLine string
}

// Run executes the full SEC + Form 4 + macro + world/company news + LLM (batch or per-company)
// + interactive fallback chain + scoring + report pipeline.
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

	apiKey := strings.TrimSpace(opts.APIKey)
	var activeClient *analyzer.Client
	triedModels := make(map[string]bool)
	initialDisplay := "quant-only"

	if apiKey != "" {
		activeClient, err = analyzer.NewClientWithThinking(apiKey, opts.Model, opts.ThinkingLevel)
		if err != nil {
			return nil, err
		}
		triedModels[strings.ToLower(activeClient.Model())] = true
		initialDisplay = activeClient.DisplayModel()
		modeName := "per spółka"
		if opts.BatchMode {
			modeName = "BATCH (1 zapytanie)"
		}
		emit("LLM aktywny: %s | Tryb: %s | Horyzont: %s (%s)", initialDisplay, modeName, hLabel, hTag)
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

	// Phase 1: gather all market, SEC, Form 4, and news data once (reused if switching models).
	gathered := make([]gatheredCompany, 0, len(companies))
	prices := make(map[string]*collector.PriceSnapshot, len(companies))
	newsByTicker := make(map[string][]models.SourceDocument, len(companies))

	for idx, comp := range companies {
		if ctx.Err() != nil {
			emit("Przekroczono limit czasu podczas pobierania danych — zapisuję dotychczas zebrane spółki (%d).", len(gathered))
			break
		}
		emit("[%d/%d] Pobieram dane %s (%s)...", idx+1, len(companies), comp.Ticker, comp.Name)

		corpFilings, fErr := edgar.FetchRecentFilings(ctx, comp, corpForms, opts.FilingsPerCo)
		if fErr != nil {
			emit("  ostrzeżenie (10-K/10-Q/8-K) %s: %v", comp.Ticker, fErr)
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
		priceLine := ""
		if pErr != nil {
			emit("  ostrzeżenie (cena) %s: %v", comp.Ticker, pErr)
		} else {
			prices[comp.Ticker] = priceSnap
			priceLine = fmt.Sprintf("Recent stock price: $%.2f (as of %s, 4W change %+.1f%%, vs 3M high %+.1f%%)",
				priceSnap.Price, priceSnap.AsOfDate, priceSnap.Return4WPct, priceSnap.DistFrom3MHighPct)
		}

		var snippet8K string
		if activeClient != nil {
			for _, f := range corpFilings {
				if f.Form == "8-K" && f.PrimaryDocURL != "" {
					limit8K := 3500
					if opts.BatchMode {
						limit8K = 1800
					}
					if txt, sErr := edgar.FetchFilingSnippet(ctx, f.PrimaryDocURL, limit8K); sErr == nil {
						snippet8K = txt
					}
					break
				}
			}
		}

		gathered = append(gathered, gatheredCompany{
			comp:      comp,
			filings:   corpFilings,
			insider:   insider,
			fin:       fin,
			headlines: headlines,
			priceSnap: priceSnap,
			snippet8K: snippet8K,
			priceLine: priceLine,
		})
	}

	// Phase 2: LLM evaluation (batch 1-request OR per-company) with interactive model fallback chain.
	signalsByTicker := make(map[string]*analyzer.Signal, len(gathered))
	modelByTicker := make(map[string]string, len(gathered))
	llmOK, llmFail := 0, 0
	usedModelsSet := make(map[string]struct{})

	askSwitchModel := func(failedClient *analyzer.Client, failErr error) *analyzer.Client {
		if opts.PromptFallback == nil || apiKey == "" || ctx.Err() != nil {
			return nil
		}
		for {
			next, ok := analyzer.NextFallback(failedClient.Model(), triedModels)
			if !ok {
				emit("Brak kolejnych modeli w łańcuchu fallback.")
				return nil
			}
			triedModels[strings.ToLower(next.Model)] = true

			cand, cErr := analyzer.NewClientWithThinking(apiKey, next.Model, next.ThinkingLevel)
			if cErr != nil {
				continue
			}
			if opts.PromptFallback(ctx, failedClient.DisplayModel(), failErr.Error(), cand.DisplayModel()) {
				emit("Przełączam model AI: %s -> %s", failedClient.DisplayModel(), cand.DisplayModel())
				return cand
			}
			emit("Użytkownik zrezygnował z przełączenia na %s — przechodzę do fallbacku bez LLM i zapisuję wyniki.", cand.DisplayModel())
			return nil
		}
	}

	if activeClient != nil && len(gathered) > 0 {
		lastDisplay := activeClient.DisplayModel()
		if opts.BatchMode {
			batchInputs := make([]analyzer.CompanyInput, 0, len(gathered))
			for _, g := range gathered {
				batchInputs = append(batchInputs, analyzer.CompanyInput{
					Company:      g.comp,
					AsOfDate:     asOf,
					HorizonDays:  normDays,
					Financials:   g.fin,
					Insider:      g.insider,
					Filings:      g.filings,
					Latest8KText: g.snippet8K,
					News:         g.headlines,
					MacroNote:    g.priceLine,
				})
			}

			for activeClient != nil {
				if ctx.Err() != nil {
					emit("Przekroczono limit czasu biegu — zapisuję wyniki bez LLM.")
					for _, g := range gathered {
						modelByTicker[g.comp.Ticker] = "fallback:" + lastDisplay
						llmFail++
					}
					break
				}
				lastDisplay = activeClient.DisplayModel()
				emit("Wysyłam BATCH (%d spółek w 1 zapytaniu) do %s...", len(batchInputs), lastDisplay)
				sigMap, bErr := activeClient.AnalyzeBatch(ctx, batchInputs, asOf, normDays, combinedMacro, worldNews)
				if bErr == nil && len(sigMap) > 0 {
					usedModelsSet[lastDisplay] = struct{}{}
					for _, g := range gathered {
						if sig, ok := sigMap[g.comp.Ticker]; ok && sig != nil {
							signalsByTicker[g.comp.Ticker] = sig
							modelByTicker[g.comp.Ticker] = lastDisplay
							llmOK++
						} else {
							modelByTicker[g.comp.Ticker] = "fallback:" + lastDisplay
							llmFail++
						}
					}
					emit("BATCH OK (%s): otrzymano %d/%d spółek.", lastDisplay, llmOK, len(gathered))
					break
				}
				emit("ostrzeżenie (BATCH %s): %v", lastDisplay, bErr)
				nextClient := askSwitchModel(activeClient, bErr)
				if nextClient == nil {
					for _, g := range gathered {
						modelByTicker[g.comp.Ticker] = "fallback:" + lastDisplay
						llmFail++
					}
					break
				}
				activeClient = nextClient
				lastDisplay = activeClient.DisplayModel()
			}
		} else {
			skipRemaining := false
			for _, g := range gathered {
				if skipRemaining || ctx.Err() != nil {
					if ctx.Err() != nil && !skipRemaining {
						emit("Przekroczono limit czasu biegu — zapisuję dotychczasowe wyniki bez dalszych zapytań LLM.")
						skipRemaining = true
					}
					modelByTicker[g.comp.Ticker] = "fallback:" + lastDisplay
					llmFail++
					continue
				}

				companyMacro := combinedMacro
				if g.priceLine != "" {
					if companyMacro != "" {
						companyMacro += " | " + g.priceLine
					} else {
						companyMacro = g.priceLine
					}
				}
				in := analyzer.CompanyInput{
					Company:      g.comp,
					AsOfDate:     asOf,
					HorizonDays:  normDays,
					Financials:   g.fin,
					Insider:      g.insider,
					Filings:      g.filings,
					Latest8KText: g.snippet8K,
					News:         g.headlines,
					WorldNews:    worldNews,
					MacroNote:    companyMacro,
				}

				for {
					lastDisplay = activeClient.DisplayModel()
					sig, sErr := activeClient.AnalyzeCompany(ctx, in)
					if sErr == nil && sig != nil {
						signalsByTicker[g.comp.Ticker] = sig
						modelByTicker[g.comp.Ticker] = lastDisplay
						usedModelsSet[lastDisplay] = struct{}{}
						llmOK++
						emit("  LLM OK %s (%s)", g.comp.Ticker, lastDisplay)
						break
					}
					if ctx.Err() != nil {
						emit("Przekroczono limit czasu biegu (%s) — zapisuję dotychczasowe wyniki bez dalszych zapytań LLM.", g.comp.Ticker)
						modelByTicker[g.comp.Ticker] = "fallback:" + lastDisplay
						llmFail++
						skipRemaining = true
						break
					}
					emit("  ostrzeżenie (LLM %s) %s: %v", lastDisplay, g.comp.Ticker, sErr)
					nextClient := askSwitchModel(activeClient, sErr)
					if nextClient == nil {
						// Stop calling the failing model for all remaining companies and save immediately.
						modelByTicker[g.comp.Ticker] = "fallback:" + lastDisplay
						llmFail++
						skipRemaining = true
						break
					}
					activeClient = nextClient
					lastDisplay = activeClient.DisplayModel()
				}
			}
		}
	}

	// Phase 3: scoring, separate prediction files, and Markdown audit report (always saved, even after timeout/abort).
	results := make([]models.AnalysisResult, 0, len(gathered))
	predRecords := make([]storage.PredictionRecord, 0, len(gathered))

	for _, g := range gathered {
		sig := signalsByTicker[g.comp.Ticker]
		recModel := modelByTicker[g.comp.Ticker]
		if recModel == "" {
			recModel = "quant-only"
		}

		score, forecast, summary := scoring.Evaluate(g.fin, g.insider, sig, normDays)

		sources := make([]string, 0, len(g.filings)+len(g.headlines))
		for _, f := range g.filings {
			sources = append(sources, f.PrimaryDocURL)
		}
		for _, h := range g.headlines {
			if h.URL != "" {
				sources = append(sources, h.URL)
			}
		}

		results = append(results, models.AnalysisResult{
			GeneratedAt:   time.Now().UTC(),
			Company:       g.comp,
			LatestFilings: g.filings,
			Financials:    g.fin,
			Insider:       g.insider,
			Market:        marketCtx,
			Score:         score,
			Forecast:      forecast,
			Summary:       summary,
			Sources:       sources,
		})

		entryPrice := 0.0
		if g.priceSnap != nil && g.priceSnap.Price > 0 {
			entryPrice = g.priceSnap.Price
		}
		predRecords = append(predRecords, storage.PredictionRecord{
			RunDate:      asOf,
			RunTime:      runTime,
			HorizonDays:  normDays,
			HorizonTag:   hTag,
			HorizonLabel: hLabel,
			DueDate:      dueDate,
			Ticker:       g.comp.Ticker,
			CompanyName:  g.comp.Name,
			Model:        recModel,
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

	finalModelLabel := initialDisplay
	if apiKey != "" {
		var usedList []string
		for m := range usedModelsSet {
			usedList = append(usedList, m)
		}
		sort.Strings(usedList)
		if len(usedList) > 0 {
			finalModelLabel = strings.Join(usedList, " + ")
		}
		emit("Podsumowanie LLM: AI OK %d/%d, fallback: %d", llmOK, llmOK+llmFail, llmFail)
		if llmFail > 0 {
			finalModelLabel = fmt.Sprintf("%s (AI OK %d/%d)", finalModelLabel, llmOK, llmOK+llmFail)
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
