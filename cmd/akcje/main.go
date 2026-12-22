package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/tomik76/akcje/internal/agent"
	"github.com/tomik76/akcje/internal/analyzer"
	"github.com/tomik76/akcje/internal/collector"
	"github.com/tomik76/akcje/internal/scoring"
	"github.com/tomik76/akcje/internal/storage"
	"github.com/tomik76/akcje/internal/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	guiMode := flag.Bool("gui", false, "start local Polish web GUI on -addr (default 127.0.0.1:8080)")
	addr := flag.String("addr", "127.0.0.1:8080", "listen address for -gui (localhost only by default)")

	watchlistPath := flag.String("watchlist", "configs/watchlist.json", "path to JSON watchlist file")
	userAgent := flag.String("user-agent", "", "SEC EDGAR User-Agent header (or set SEC_USER_AGENT env var)")
	model := flag.String("model", "", "Gemini model ID (default: gemini-3.5-flash-lite, or GEMINI_MODEL env var)")
	thinkingLevel := flag.String("thinking", "", "Gemini thinking level (model-dependent: MINIMAL, LOW, MEDIUM, HIGH, XHIGH; empty = model default)")
	batchMode := flag.Bool("batch", true, "evaluate all companies in a single LLM request (saves RPD quota)")
	macroNote := flag.String("macro", "", "optional extra macro note appended to live FRED indicators")
	horizonDays := flag.Int("horizon", 28, "forecast horizon in calendar days: 1, 2, 3, 4, 7, 14, 28, or 56")
	limit := flag.Int("limit", 0, "max companies to scan in CLI mode (0 = all)")
	filingsPerCo := flag.Int("filings", 5, "number of recent 10-K/10-Q/8-K filings per company")
	form4Days := flag.Int("form4-days", 60, "lookback days for Form 4 insider XML trades")
	newsMax := flag.Int("news", 8, "max recent RSS news headlines per company (0 = disable)")
	predictionsDir := flag.String("ledger", "data/predictions", "directory where each prediction is saved as its own JSON file")
	reportsDir := flag.String("reports", "data/reports", "directory where Markdown review reports are saved")
	gradeMode := flag.Bool("grade", false, "grade all due prediction files in -ledger and exit")
	outPath := flag.String("out", "data/latest_analysis.json", "path to save/load latest ranking preview JSON")
	flag.Parse()

	normDays, _, _ := scoring.NormalizeHorizon(*horizonDays)

	ua := strings.TrimSpace(*userAgent)
	if ua == "" {
		ua = strings.TrimSpace(os.Getenv("SEC_USER_AGENT"))
	}
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	chosenModel := strings.TrimSpace(*model)
	if chosenModel == "" {
		chosenModel = strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	}
	if chosenModel == "" {
		chosenModel = analyzer.DefaultModel
	}

	// Mode 1: embedded Polish localhost Web GUI.
	if *guiMode {
		srv := web.NewServer(web.Config{
			Addr:            *addr,
			WatchlistPath:   *watchlistPath,
			PredictionsDir:  *predictionsDir,
			ReportsDir:      *reportsDir,
			OutPath:         *outPath,
			UserAgent:       ua,
			APIKey:          apiKey,
			DefaultModel:    chosenModel,
			DefaultThinking: *thinkingLevel,
			DefaultHorizon:  normDays,
		})
		return srv.ListenAndServe()
	}

	// Mode 2: grade all due prediction files (no SEC/Gemini keys needed).
	if *gradeMode {
		if strings.TrimSpace(*predictionsDir) == "" {
			return fmt.Errorf("-ledger directory is required with -grade")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		marketClient := collector.NewMarketClient()
		asOf := time.Now().UTC().Format("2006-01-02")
		rep, err := storage.GradeDue(ctx, *predictionsDir, asOf, marketClient.FetchCloseOnOrAfter)
		if err != nil {
			return err
		}
		fmt.Printf("=== AKCJE GRADING REPORT (%s | dir: %s) ===\n", asOf, *predictionsDir)
		fmt.Printf("Newly graded: %d | Total graded: %d | Pending: %d\n",
			rep.NewlyGraded, rep.TotalGraded, rep.PendingCount)
		if rep.TotalGraded > 0 {
			fmt.Printf("Hit rate: %.1f%% | Avg Brier: %.4f (coin-flip = 0.2500) | Avg return on UP calls: %+.2f%%\n",
				rep.HitRatePct, rep.AvgBrier, rep.AvgReturnUpCallsPct)
		}
		for _, r := range rep.NewlyGradedRows {
			mark := "MISS"
			if (r.ProbUp >= 0.5) == r.OutcomeUp {
				mark = "HIT"
			}
			fmt.Printf("  [%s] %-6s %-3s %-28s run=%s due=%s entry=$%.2f exit=$%.2f (%+.2f%%) prob_up=%.1f%% brier=%.4f (%s)\n",
				mark, r.Ticker, r.HorizonTag, r.Model, r.RunDate, r.GradedDate, r.EntryPrice, r.ExitPrice, r.ReturnPct, r.ProbUp*100, r.BrierScore, r.FileName)
		}
		return nil
	}

	// Mode 3: standard CLI run with interactive stdin fallback prompt.
	reader := bufio.NewReader(os.Stdin)
	promptCLI := func(_ context.Context, failedModel, errMsg, nextDisplay string) bool {
		if len(errMsg) > 260 {
			errMsg = errMsg[:260] + "..."
		}
		fmt.Fprintf(os.Stderr, "\n[!] Model %s nie odpowiedział:\n    %s\n", failedModel, errMsg)
		fmt.Fprintf(os.Stderr, "    Czy spróbować %s? [t/N]: ", nextDisplay)
		line, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		return ans == "t" || ans == "tak" || ans == "y" || ans == "yes"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	res, err := agent.Run(ctx, agent.Options{
		WatchlistPath:  *watchlistPath,
		UserAgent:      ua,
		APIKey:         apiKey,
		Model:          chosenModel,
		ThinkingLevel:  *thinkingLevel,
		BatchMode:      *batchMode,
		MacroNote:      *macroNote,
		HorizonDays:    normDays,
		Limit:          *limit,
		FilingsPerCo:   *filingsPerCo,
		Form4Days:      *form4Days,
		NewsMax:        *newsMax,
		PredictionsDir: *predictionsDir,
		ReportsDir:     *reportsDir,
		OutPath:        *outPath,
		PromptFallback: promptCLI,
	}, func(msg string) {
		fmt.Println(msg)
	})
	if err != nil {
		return err
	}

	fmt.Printf("\n=== AKCJE RANKING (%s | %s | %s) ===\n", res.AsOfDate, res.HorizonLabel, res.ModelUsed)
	fmt.Printf("%-6s %-8s %-7s %-6s %-7s %-7s %-6s %-6s %-6s %-6s %-10s %-6s\n",
		"TICKER", "PRICE", "4W_CHG", "SCORE", "PROB_UP", "PROB_DN", "FUND", "INSDR", "CAT", "SENT", "NET_F4", "CONF")
	for _, r := range res.Results {
		priceStr, chgStr := "-", "-"
		if ps := res.Prices[r.Company.Ticker]; ps != nil {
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

	if res.ReviewReportPath != "" {
		fmt.Printf("\nRaport do oceny AI: %s\n", res.ReviewReportPath)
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
