package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tomik76/akcje/internal/agent"
	"github.com/tomik76/akcje/internal/analyzer"
	"github.com/tomik76/akcje/internal/collector"
	"github.com/tomik76/akcje/internal/models"
	"github.com/tomik76/akcje/internal/report"
	"github.com/tomik76/akcje/internal/scoring"
	"github.com/tomik76/akcje/internal/storage"
	"github.com/tomik76/akcje/internal/watchlist"
)

//go:embed index.html
var indexHTML []byte

// Config configures the embedded Polish web GUI server.
type Config struct {
	Addr           string
	WatchlistPath  string
	PredictionsDir string
	ReportsDir     string
	OutPath        string
	UserAgent      string
	APIKey         string
	DefaultModel   string
	DefaultHorizon int
}

// Server serves the embedded dashboard and JSON API on localhost.
type Server struct {
	cfg    Config
	market *collector.MarketClient

	mu           sync.Mutex
	running      bool
	runSeq       int
	lastErr      string
	logs         []string
	results      []models.AnalysisResult
	prices       map[string]*collector.PriceSnapshot
	worldNews    []models.SourceDocument
	marketCtx    models.MarketContext
	modelUsed    string
	horizonLabel string
	lastReview   string
}

// NewServer constructs a Server and preloads the latest saved JSON snapshot if present.
func NewServer(cfg Config) *Server {
	if strings.TrimSpace(cfg.Addr) == "" {
		cfg.Addr = "127.0.0.1:8080"
	}
	if strings.TrimSpace(cfg.DefaultModel) == "" {
		cfg.DefaultModel = analyzer.DefaultModel
	}
	if strings.TrimSpace(cfg.PredictionsDir) == "" {
		cfg.PredictionsDir = "data/predictions"
	}
	if strings.TrimSpace(cfg.ReportsDir) == "" {
		cfg.ReportsDir = "data/reports"
	}
	normDays, _, hLabel := scoring.NormalizeHorizon(cfg.DefaultHorizon)
	cfg.DefaultHorizon = normDays

	s := &Server{
		cfg:          cfg,
		market:       collector.NewMarketClient(),
		prices:       make(map[string]*collector.PriceSnapshot),
		modelUsed:    cfg.DefaultModel,
		horizonLabel: hLabel,
	}
	s.preloadSnapshot()
	return s
}

func (s *Server) preloadSnapshot() {
	if strings.TrimSpace(s.cfg.OutPath) == "" {
		return
	}
	data, err := os.ReadFile(s.cfg.OutPath)
	if err != nil {
		return
	}
	var res []models.AnalysisResult
	if err := json.Unmarshal(data, &res); err != nil || len(res) == 0 {
		return
	}
	s.results = res
	s.marketCtx = res[0].Market
	_, _, s.horizonLabel = scoring.NormalizeHorizon(res[0].Forecast.HorizonDays)
}

// ListenAndServe starts the localhost HTTP server.
func (s *Server) ListenAndServe() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/models", s.handleModels)
	mux.HandleFunc("POST /api/watchlist/add", s.handleWatchlistAdd)
	mux.HandleFunc("POST /api/watchlist/remove", s.handleWatchlistRemove)
	mux.HandleFunc("POST /api/run", s.handleRun)
	mux.HandleFunc("GET /api/ledger", s.handleLedger)
	mux.HandleFunc("GET /api/prediction", s.handlePredictionFile)
	mux.HandleFunc("GET /api/reviews", s.handleReviewsList)
	mux.HandleFunc("GET /api/review", s.handleReviewFile)
	mux.HandleFunc("POST /api/grade", s.handleGrade)

	srv := &http.Server{
		Addr:              s.cfg.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Printf("akcje GUI działa pod adresem: http://%s\n", s.cfg.Addr)
	return srv.ListenAndServe()
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(indexHTML)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	wl, _ := watchlist.Load(s.cfg.WatchlistPath)

	s.mu.Lock()
	results := s.results
	prices := make(map[string]float64, len(s.prices))
	chg4W := make(map[string]float64, len(s.prices))
	for k, v := range s.prices {
		if v != nil {
			prices[k] = v.Price
			chg4W[k] = v.Return4WPct
		}
	}
	worldNews := s.worldNews
	market := s.marketCtx
	running := s.running
	runSeq := s.runSeq
	lastErr := s.lastErr
	logs := append([]string(nil), s.logs...)
	modelUsed := s.modelUsed
	hLabel := s.horizonLabel
	lastReview := s.lastReview
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"watchlist":       wl,
		"results":         results,
		"prices":          prices,
		"changes_4w":      chg4W,
		"world_news":      worldNews,
		"market":          market,
		"models":          analyzer.DefaultModels(),
		"default_model":   s.cfg.DefaultModel,
		"model_used":      modelUsed,
		"horizons":        scoring.SupportedHorizons(),
		"default_horizon": s.cfg.DefaultHorizon,
		"horizon_label":   hLabel,
		"predictions_dir": s.cfg.PredictionsDir,
		"reports_dir":     s.cfg.ReportsDir,
		"last_review":     lastReview,
		"has_gemini_key":  strings.TrimSpace(s.cfg.APIKey) != "",
		"has_sec_ua":      strings.TrimSpace(s.cfg.UserAgent) != "",
		"running":         running,
		"run_seq":         runSeq,
		"last_error":      lastErr,
		"logs":            logs,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	running := s.running
	runSeq := s.runSeq
	lastErr := s.lastErr
	logs := append([]string(nil), s.logs...)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"running":    running,
		"run_seq":    runSeq,
		"last_error": lastErr,
		"logs":       logs,
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.cfg.APIKey) == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"models":  analyzer.DefaultModels(),
			"source":  "default",
			"message": "Brak GEMINI_API_KEY — wyświetlono domyślną listę modeli.",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	list, err := analyzer.ListModels(ctx, s.cfg.APIKey)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"models":  analyzer.DefaultModels(),
			"source":  "default",
			"message": "Nie udało się pobrać modeli z API (" + err.Error() + ") — użyto domyślnej listy.",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models":  list,
		"source":  "api",
		"message": fmt.Sprintf("Pobrano %d modeli z Google Gemini API.", len(list)),
	})
}

func (s *Server) handleWatchlistAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ticker   string `json:"ticker"`
		Name     string `json:"name"`
		Exchange string `json:"exchange"`
		CIK      string `json:"cik"`
		Sector   string `json:"sector"`
		Theme    string `json:"theme"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe dane JSON.")
		return
	}

	ticker := strings.ToUpper(strings.TrimSpace(req.Ticker))
	if ticker == "" {
		writeError(w, http.StatusBadRequest, "Podaj symbol spółki (ticker), np. AAPL lub MSFT.")
		return
	}

	list, err := watchlist.Load(s.cfg.WatchlistPath)
	if err != nil && !os.IsNotExist(err) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, c := range list {
		if strings.EqualFold(c.Ticker, ticker) {
			writeError(w, http.StatusConflict, fmt.Sprintf("Spółka %s jest już na liście.", ticker))
			return
		}
	}

	cik := strings.TrimSpace(req.CIK)
	name := strings.TrimSpace(req.Name)
	if cik == "" {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		found, lErr := watchlist.LookupSECCIK(ctx, s.cfg.UserAgent, ticker)
		cancel()
		if lErr != nil {
			writeError(w, http.StatusBadRequest, lErr.Error())
			return
		}
		cik = found.CIK
		if name == "" {
			name = found.Name
		}
	}
	if name == "" {
		name = ticker
	}
	exchange := strings.ToUpper(strings.TrimSpace(req.Exchange))
	if exchange == "" {
		exchange = "US"
	}

	list = append(list, models.Company{
		Ticker:   ticker,
		Name:     name,
		Exchange: exchange,
		CIK:      cik,
		Sector:   strings.TrimSpace(req.Sector),
		Theme:    strings.TrimSpace(req.Theme),
	})
	if err := watchlist.Save(s.cfg.WatchlistPath, list); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	normalized, _ := watchlist.Load(s.cfg.WatchlistPath)
	writeJSON(w, http.StatusOK, map[string]any{"watchlist": normalized})
}

func (s *Server) handleWatchlistRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ticker string `json:"ticker"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe dane JSON.")
		return
	}
	ticker := strings.ToUpper(strings.TrimSpace(req.Ticker))
	list, err := watchlist.Load(s.cfg.WatchlistPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	filtered := make([]models.Company, 0, len(list))
	removed := false
	for _, c := range list {
		if strings.EqualFold(c.Ticker, ticker) {
			removed = true
			continue
		}
		filtered = append(filtered, c)
	}
	if !removed {
		writeError(w, http.StatusNotFound, "Nie znaleziono spółki na liście.")
		return
	}
	if len(filtered) == 0 {
		writeError(w, http.StatusBadRequest, "Lista nie może być pusta — zostaw co najmniej jedną spółkę.")
		return
	}
	if err := watchlist.Save(s.cfg.WatchlistPath, filtered); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"watchlist": filtered})
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model       string `json:"model"`
		HorizonDays int    `json:"horizon_days"`
		MacroNote   string `json:"macro_note"`
		Filings     int    `json:"filings"`
		Form4Days   int    `json:"form4_days"`
		NewsMax     int    `json:"news_max"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe dane JSON.")
		return
	}

	if strings.TrimSpace(s.cfg.UserAgent) == "" {
		writeError(w, http.StatusBadRequest, "Brak zmiennej środowiskowej SEC_USER_AGENT (np. akcje/0.1 email@domena.pl).")
		return
	}

	chosenModel := strings.TrimSpace(req.Model)
	if chosenModel == "" {
		chosenModel = s.cfg.DefaultModel
	}
	normDays, _, _ := scoring.NormalizeHorizon(req.HorizonDays)

	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "Analiza już trwa — poczekaj na zakończenie.")
		return
	}
	s.running = true
	s.lastErr = ""
	s.logs = []string{"Rozpoczynam analizę..."}
	s.runSeq++
	s.mu.Unlock()

	go s.executeRun(agent.Options{
		WatchlistPath:  s.cfg.WatchlistPath,
		UserAgent:      s.cfg.UserAgent,
		APIKey:         s.cfg.APIKey,
		Model:          chosenModel,
		MacroNote:      req.MacroNote,
		HorizonDays:    normDays,
		FilingsPerCo:   req.Filings,
		Form4Days:      req.Form4Days,
		NewsMax:        req.NewsMax,
		PredictionsDir: s.cfg.PredictionsDir,
		ReportsDir:     s.cfg.ReportsDir,
		OutPath:        s.cfg.OutPath,
	})

	writeJSON(w, http.StatusAccepted, map[string]any{"status": "started"})
}

func (s *Server) executeRun(opts agent.Options) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	appendLog := func(line string) {
		stamped := time.Now().Format("15:04:05") + "  " + line
		s.mu.Lock()
		s.logs = append(s.logs, stamped)
		if len(s.logs) > 250 {
			s.logs = s.logs[len(s.logs)-250:]
		}
		s.mu.Unlock()
	}

	res, err := agent.Run(ctx, opts, appendLog)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	s.runSeq++
	if err != nil {
		s.lastErr = err.Error()
		s.logs = append(s.logs, time.Now().Format("15:04:05")+"  BŁĄD: "+err.Error())
		return
	}
	s.results = res.Results
	s.prices = res.Prices
	s.worldNews = res.WorldNews
	s.marketCtx = res.Market
	s.modelUsed = res.ModelUsed
	s.horizonLabel = res.HorizonLabel
	s.lastReview = res.ReviewReportPath
	s.logs = append(s.logs, fmt.Sprintf("%s  Zakończono: %d spółek (model: %s, horyzont: %s, plików: %d).",
		time.Now().Format("15:04:05"), len(res.Results), res.ModelUsed, res.HorizonLabel, len(res.SavedFiles)))
}

func (s *Server) handleLedger(w http.ResponseWriter, r *http.Request) {
	recs, err := storage.LoadDir(s.cfg.PredictionsDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"records": recs,
		"dir":     s.cfg.PredictionsDir,
	})
}

func (s *Server) handlePredictionFile(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("file")
	rec, err := storage.ReadFile(s.cfg.PredictionsDir, name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleReviewsList(w http.ResponseWriter, r *http.Request) {
	files, err := report.ListReviewFiles(s.cfg.ReportsDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dir":   s.cfg.ReportsDir,
		"files": files,
	})
}

func (s *Server) handleReviewFile(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("file")
	content, err := report.ReadReviewFile(s.cfg.ReportsDir, name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Query().Get("download") == "1" {
		safeName := strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(strings.TrimSpace(name))
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(content))
}

func (s *Server) handleGrade(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	asOf := time.Now().UTC().Format("2006-01-02")
	rep, err := storage.GradeDue(ctx, s.cfg.PredictionsDir, asOf, s.market.FetchCloseOnOrAfter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	recs, _ := storage.LoadDir(s.cfg.PredictionsDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"report":  rep,
		"records": recs,
		"dir":     s.cfg.PredictionsDir,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
