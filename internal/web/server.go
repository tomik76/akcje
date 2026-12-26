package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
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
	Addr            string
	WatchlistPath   string
	PredictionsDir  string
	ReportsDir      string
	OutPath         string
	UserAgent       string
	APIKey          string
	DefaultModel    string
	DefaultThinking string
	DefaultHorizon  int
}

// FallbackPrompt holds an active question waiting for user approval to switch models.
type FallbackPrompt struct {
	ID          int    `json:"id"`
	FailedModel string `json:"failed_model"`
	Error       string `json:"error"`
	NextModel   string `json:"next_model"`
}

// QuantumDecision stores one binary KUP/NIE draw weighted by a specific prediction file's prob_up.
type QuantumDecision struct {
	FileName string  `json:"file_name"`
	Ticker   string  `json:"ticker"`
	RawValue uint16  `json:"raw_value"`
	RollPct  float64 `json:"roll_pct"`
	ProbUp   float64 `json:"prob_up"`
	Decision string  `json:"decision"` // "KUP" or "NIE"
	Source   string  `json:"source"`
	RolledAt string  `json:"rolled_at"`
}

// Server serves the embedded dashboard and JSON API on localhost.
type Server struct {
	cfg         Config
	quantumPath string
	market      *collector.MarketClient

	mu              sync.Mutex
	running         bool
	runSeq          int
	lastErr         string
	logs            []string
	worldNews       []models.SourceDocument
	marketCtx       models.MarketContext
	modelUsed       string
	horizonLabel    string
	lastReview      string
	fallbackSeq     int
	pendingFallback *FallbackPrompt
	fallbackCh      chan bool
	quantum         map[string]QuantumDecision // keyed by prediction file_name
}

// NewServer constructs a Server and preloads persisted quantum decisions and latest macro context.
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

	cleanPredDir := filepath.Clean(cfg.PredictionsDir)
	qPath := filepath.Join(filepath.Dir(cleanPredDir), "quantum_decisions.json")

	s := &Server{
		cfg:          cfg,
		quantumPath:  qPath,
		market:       collector.NewMarketClient(),
		quantum:      make(map[string]QuantumDecision),
		modelUsed:    cfg.DefaultModel,
		horizonLabel: hLabel,
	}
	s.preloadMacro()
	s.loadQuantumDecisions()
	return s
}

func (s *Server) preloadMacro() {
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
	s.marketCtx = res[0].Market
	_, _, s.horizonLabel = scoring.NormalizeHorizon(res[0].Forecast.HorizonDays)
}

func (s *Server) loadQuantumDecisions() {
	data, err := os.ReadFile(s.quantumPath)
	if err != nil {
		return
	}
	var loaded map[string]QuantumDecision
	if err := json.Unmarshal(data, &loaded); err != nil || loaded == nil {
		return
	}
	s.quantum = loaded
}

func saveQuantumMapAtomic(path string, dataMap map[string]QuantumDecision) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(dataMap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmpDir := dir
	if tmpDir == "" {
		tmpDir = "."
	}
	tmp, err := os.CreateTemp(tmpDir, ".quantum-*.tmp")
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
	mux.HandleFunc("POST /api/fallback/decide", s.handleFallbackDecide)
	mux.HandleFunc("POST /api/quantum/roll", s.handleQuantumRoll)
	mux.HandleFunc("GET /api/ledger", s.handleLedger)
	mux.HandleFunc("GET /api/prediction", s.handlePredictionFile)
	mux.HandleFunc("POST /api/predictions/apply-audit", s.handleApplyAudit)
	mux.HandleFunc("GET /api/reviews", s.handleReviewsList)
	mux.HandleFunc("GET /api/review", s.handleReviewFile)
	mux.HandleFunc("POST /api/review/run", s.handleRunReview)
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
	worldNews := s.worldNews
	market := s.marketCtx
	running := s.running
	runSeq := s.runSeq
	lastErr := s.lastErr
	logs := append([]string(nil), s.logs...)
	modelUsed := s.modelUsed
	hLabel := s.horizonLabel
	lastReview := s.lastReview
	pending := s.pendingFallback
	qCopy := make(map[string]QuantumDecision, len(s.quantum))
	for k, v := range s.quantum {
		qCopy[k] = v
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"watchlist":        wl,
		"world_news":       worldNews,
		"market":           market,
		"models":           analyzer.DefaultModels(),
		"default_model":    s.cfg.DefaultModel,
		"default_thinking": s.cfg.DefaultThinking,
		"model_used":       modelUsed,
		"horizons":         scoring.SupportedHorizons(),
		"default_horizon":  s.cfg.DefaultHorizon,
		"horizon_label":    hLabel,
		"predictions_dir":  s.cfg.PredictionsDir,
		"reports_dir":      s.cfg.ReportsDir,
		"last_review":      lastReview,
		"has_gemini_key":   strings.TrimSpace(s.cfg.APIKey) != "",
		"has_sec_ua":       strings.TrimSpace(s.cfg.UserAgent) != "",
		"has_anu_key":      strings.TrimSpace(os.Getenv("ANU_QRNG_API_KEY")) != "",
		"running":          running,
		"run_seq":          runSeq,
		"last_error":       lastErr,
		"logs":             logs,
		"pending_fallback": pending,
		"quantum":          qCopy,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	running := s.running
	runSeq := s.runSeq
	lastErr := s.lastErr
	logs := append([]string(nil), s.logs...)
	pending := s.pendingFallback
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"running":          running,
		"run_seq":          runSeq,
		"last_error":       lastErr,
		"logs":             logs,
		"pending_fallback": pending,
	})
}

// handleQuantumRoll fetches real ANU QRNG numbers in 1 request for the exact prediction
// files passed in {"files": [...]} and persists the decisions keyed by file_name.
func (s *Server) handleQuantumRoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Files []string `json:"files"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe dane JSON.")
		return
	}
	if len(req.Files) == 0 {
		writeError(w, http.StatusBadRequest, "Brak wybranych plików prognoz do losowania.")
		return
	}

	targets := make([]storage.PredictionRecord, 0, len(req.Files))
	for _, fname := range req.Files {
		rec, err := storage.ReadFile(s.cfg.PredictionsDir, fname)
		if err != nil {
			continue
		}
		if rec.FileName == "" {
			rec.FileName = fname
		}
		targets = append(targets, rec)
	}
	if len(targets) == 0 {
		writeError(w, http.StatusBadRequest, "Nie udało się odczytać żadnych wybranych plików prognoz.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()

	anuKey := strings.TrimSpace(os.Getenv("ANU_QRNG_API_KEY"))
	qrng := collector.FetchQuantumUint16(ctx, len(targets), anuKey)
	rolledAt := time.Now().Format("2006-01-02 15:04:05")

	s.mu.Lock()
	for i, rec := range targets {
		raw := qrng.Values[i]
		roll := float64(raw) / 65536.0
		decision := "NIE"
		if roll < rec.ProbUp {
			decision = "KUP"
		}
		s.quantum[rec.FileName] = QuantumDecision{
			FileName: rec.FileName,
			Ticker:   rec.Ticker,
			RawValue: raw,
			RollPct:  math.Round(roll*1000) / 10,
			ProbUp:   rec.ProbUp,
			Decision: decision,
			Source:   qrng.Source,
			RolledAt: rolledAt,
		}
	}
	qCopy := make(map[string]QuantumDecision, len(s.quantum))
	for k, v := range s.quantum {
		qCopy[k] = v
	}
	s.mu.Unlock()

	if err := saveQuantumMapAtomic(s.quantumPath, qCopy); err != nil {
		writeError(w, http.StatusInternalServerError, "Nie udało się zapisać wyników losowania: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"quantum":         qCopy,
		"quantum_source":  qrng.Source,
		"quantum_warning": qrng.Warning,
		"quantum_at":      rolledAt,
		"rolled_count":    len(targets),
	})
}

func (s *Server) handleFallbackDecide(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Accept bool `json:"accept"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe dane JSON.")
		return
	}

	s.mu.Lock()
	ch := s.fallbackCh
	s.pendingFallback = nil
	s.fallbackCh = nil
	s.mu.Unlock()

	if ch == nil {
		writeError(w, http.StatusConflict, "Brak aktywnego pytania o zmianę modelu.")
		return
	}
	select {
	case ch <- req.Accept:
	default:
	}
	writeJSON(w, http.StatusOK, map[string]any{"accepted": req.Accept})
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
		Model         string `json:"model"`
		ThinkingLevel string `json:"thinking_level"`
		BatchMode     *bool  `json:"batch_mode"`
		HorizonDays   int    `json:"horizon_days"`
		MacroNote     string `json:"macro_note"`
		Filings       int    `json:"filings"`
		Form4Days     int    `json:"form4_days"`
		NewsMax       int    `json:"news_max"`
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
	batch := true
	if req.BatchMode != nil {
		batch = *req.BatchMode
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
	s.pendingFallback = nil
	s.fallbackCh = nil
	s.logs = []string{"Rozpoczynam analizę..."}
	s.runSeq++
	s.mu.Unlock()

	go s.executeRun(agent.Options{
		WatchlistPath:  s.cfg.WatchlistPath,
		UserAgent:      s.cfg.UserAgent,
		APIKey:         s.cfg.APIKey,
		Model:          chosenModel,
		ThinkingLevel:  req.ThinkingLevel,
		BatchMode:      batch,
		MacroNote:      req.MacroNote,
		HorizonDays:    normDays,
		FilingsPerCo:   req.Filings,
		Form4Days:      req.Form4Days,
		NewsMax:        req.NewsMax,
		PredictionsDir: s.cfg.PredictionsDir,
		ReportsDir:     s.cfg.ReportsDir,
		OutPath:        s.cfg.OutPath,
		PromptFallback: s.askUserFallback,
	})

	writeJSON(w, http.StatusAccepted, map[string]any{"status": "started"})
}

func (s *Server) askUserFallback(ctx context.Context, failedModel, errMsg, nextDisplayModel string) bool {
	ch := make(chan bool, 1)
	s.mu.Lock()
	s.fallbackSeq++
	s.pendingFallback = &FallbackPrompt{
		ID:          s.fallbackSeq,
		FailedModel: failedModel,
		Error:       truncateRunes(errMsg, 260),
		NextModel:   nextDisplayModel,
	}
	s.fallbackCh = ch
	s.logs = append(s.logs, fmt.Sprintf("%s  [DECYZJA] %s zawiódł — czekam na wybór, czy spróbować %s...",
		time.Now().Format("15:04:05"), failedModel, nextDisplayModel))
	s.mu.Unlock()

	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()

	select {
	case accept := <-ch:
		return accept
	case <-timer.C:
		s.clearPendingFallback(ch)
		return false
	case <-ctx.Done():
		s.clearPendingFallback(ch)
		return false
	}
}

func (s *Server) clearPendingFallback(ch chan bool) {
	s.mu.Lock()
	if s.fallbackCh == ch {
		s.pendingFallback = nil
		s.fallbackCh = nil
	}
	s.mu.Unlock()
}

func (s *Server) executeRun(opts agent.Options) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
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
	s.pendingFallback = nil
	s.fallbackCh = nil
	s.runSeq++
	if err != nil {
		s.lastErr = err.Error()
		s.logs = append(s.logs, time.Now().Format("15:04:05")+"  BŁĄD: "+err.Error())
		return
	}
	s.worldNews = res.WorldNews
	s.marketCtx = res.Market
	s.modelUsed = res.ModelUsed
	s.horizonLabel = res.HorizonLabel
	s.lastReview = res.ReviewReportPath
	s.logs = append(s.logs, fmt.Sprintf("%s  Zakończono: %d spółek (model: %s, horyzont: %s, plików: %d). Losowanie ANU uruchomisz w zakładce „Ranking i losowanie”.",
		time.Now().Format("15:04:05"), len(res.Results), res.ModelUsed, res.HorizonLabel, len(res.SavedFiles)))
}

func (s *Server) handleRunReview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		File          string `json:"file"`
		Model         string `json:"model"`
		ThinkingLevel string `json:"thinking_level"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe dane JSON.")
		return
	}
	if strings.TrimSpace(s.cfg.APIKey) == "" {
		writeError(w, http.StatusBadRequest, "Brak zmiennej środowiskowej GEMINI_API_KEY.")
		return
	}
	mdContent, err := report.ReadReviewFile(s.cfg.ReportsDir, req.File)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	client, err := analyzer.NewClientWithThinking(s.cfg.APIKey, req.Model, req.ThinkingLevel)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 210*time.Second)
	defer cancel()

	out, err := client.ReviewReport(ctx, mdContent)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"model":          out.Model,
		"audit_markdown": out.AuditMarkdown,
		"audit_json":     out.AuditJSON,
		"updates_count":  out.UpdatesCount,
	})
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

type auditPayload struct {
	SourceModel string            `json:"source_model"`
	RunDate     string            `json:"run_date"`
	HorizonDays int               `json:"horizon_days"`
	Updates     []auditUpdateItem `json:"updates"`
}

type auditUpdateItem struct {
	Ticker     string   `json:"ticker"`
	ProbUp     float64  `json:"prob_up"`
	TotalScore *float64 `json:"total_score,omitempty"`
	Confidence string   `json:"confidence,omitempty"`
	EntryPrice float64  `json:"entry_price,omitempty"`
	DueDate    string   `json:"due_date,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	KeyDrivers []string `json:"key_drivers,omitempty"`
	KeyRisks   []string `json:"key_risks,omitempty"`
}

func (s *Server) handleApplyAudit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Raw string `json:"raw"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Nieprawidłowe żądanie.")
		return
	}

	cleaned := extractJSONBlock(body.Raw)
	if cleaned == "" {
		writeError(w, http.StatusBadRequest, "Nie znaleziono bloku JSON we wklejonym tekście.")
		return
	}

	var payload auditPayload
	if err := json.Unmarshal([]byte(cleaned), &payload); err != nil {
		writeError(w, http.StatusBadRequest, "Błąd składni JSON: "+err.Error())
		return
	}
	if len(payload.Updates) == 0 {
		writeError(w, http.StatusBadRequest, "Lista `updates` jest pusta.")
		return
	}

	modelName := strings.TrimSpace(payload.SourceModel)
	if modelName == "" {
		modelName = "audit:gemini-review"
	} else if !strings.HasPrefix(strings.ToLower(modelName), "audit:") {
		modelName = "audit:" + modelName
	}

	existing, err := storage.LoadDir(s.cfg.PredictionsDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	now := time.Now().UTC()
	runTime := now.Format("15:04:05")
	defaultRunDate := strings.TrimSpace(payload.RunDate)
	if defaultRunDate == "" {
		defaultRunDate = now.Format("2006-01-02")
	}

	var toSave []storage.PredictionRecord
	var warnings []string

	for _, u := range payload.Updates {
		ticker := strings.ToUpper(strings.TrimSpace(u.Ticker))
		if ticker == "" {
			warnings = append(warnings, "Pominięto wpis bez tickera.")
			continue
		}

		probUp := u.ProbUp
		if probUp > 1.0 && probUp <= 100.0 {
			probUp /= 100.0
		}
		if probUp <= 0 || probUp >= 1 {
			warnings = append(warnings, fmt.Sprintf("Pominięto %s: nieprawidłowe prob_up (%.3f).", ticker, u.ProbUp))
			continue
		}
		if probUp < 0.01 {
			probUp = 0.01
		}
		if probUp > 0.99 {
			probUp = 0.99
		}
		probUp = math.Round(probUp*1000) / 1000
		probDown := math.Round((1.0-probUp)*1000) / 1000

		base := findBaselineRecord(existing, ticker, strings.TrimSpace(payload.RunDate), payload.HorizonDays)

		normDays, hTag, hLabel := scoring.NormalizeHorizon(payload.HorizonDays)
		runDate := defaultRunDate
		dueDate := u.DueDate
		entryPrice := u.EntryPrice
		companyName := ticker
		totalScore := math.Round(probUp*1000) / 10
		conf := "medium"
		var sources []string
		var drivers, risks []string
		summary := ""

		if base != nil {
			normDays, hTag, hLabel = scoring.NormalizeHorizon(base.HorizonDays)
			runDate = base.RunDate
			if dueDate == "" {
				dueDate = base.DueDate
			}
			if entryPrice <= 0 {
				entryPrice = base.EntryPrice
			}
			if base.CompanyName != "" {
				companyName = base.CompanyName
			}
			totalScore = base.TotalScore
			if base.Confidence != "" {
				conf = base.Confidence
			}
			sources = base.Sources
			drivers = base.KeyDrivers
			risks = base.KeyRisks
			summary = base.Summary
		}

		if dueDate == "" {
			if rd, pErr := time.Parse("2006-01-02", runDate); pErr == nil {
				dueDate = rd.AddDate(0, 0, normDays).Format("2006-01-02")
			} else {
				dueDate = now.AddDate(0, 0, normDays).Format("2006-01-02")
			}
		}
		if u.TotalScore != nil {
			sc := *u.TotalScore
			if sc < 0 {
				sc = 0
			}
			if sc > 100 {
				sc = 100
			}
			totalScore = math.Round(sc*10) / 10
		}
		if c := strings.ToLower(strings.TrimSpace(u.Confidence)); c == "low" || c == "medium" || c == "high" {
			conf = c
		}
		if strings.TrimSpace(u.Summary) != "" {
			summary = strings.TrimSpace(u.Summary)
		}
		if len(u.KeyDrivers) > 0 {
			drivers = u.KeyDrivers
		}
		if len(u.KeyRisks) > 0 {
			risks = u.KeyRisks
		}
		if entryPrice <= 0 {
			warnings = append(warnings, fmt.Sprintf("%s: brak ceny wejścia (plik zapisany, ale nie będzie automatycznie oceniany).", ticker))
		}

		toSave = append(toSave, storage.PredictionRecord{
			RunDate:      runDate,
			RunTime:      runTime,
			HorizonDays:  normDays,
			HorizonTag:   hTag,
			HorizonLabel: hLabel,
			DueDate:      dueDate,
			Ticker:       ticker,
			CompanyName:  companyName,
			Model:        modelName,
			EntryPrice:   entryPrice,
			TotalScore:   totalScore,
			ProbUp:       probUp,
			ProbDown:     probDown,
			Confidence:   conf,
			Summary:      summary,
			KeyDrivers:   drivers,
			KeyRisks:     risks,
			Sources:      sources,
		})
	}

	if len(toSave) == 0 {
		writeError(w, http.StatusBadRequest, "Nie zapisano żadnej korekty: "+strings.Join(warnings, " "))
		return
	}

	paths, err := storage.SaveSeparate(s.cfg.PredictionsDir, toSave)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	recs, _ := storage.LoadDir(s.cfg.PredictionsDir)

	last := toSave[0]
	writeJSON(w, http.StatusOK, map[string]any{
		"saved_count": len(paths),
		"saved_files": paths,
		"warnings":    warnings,
		"records":     recs,
		"group": map[string]any{
			"horizon_days": last.HorizonDays,
			"run_date":     last.RunDate,
			"model":        last.Model,
		},
	})
}

func extractJSONBlock(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return ""
	}
	return strings.TrimSpace(s[start : end+1])
}

func findBaselineRecord(recs []storage.PredictionRecord, ticker, runDate string, horizonDays int) *storage.PredictionRecord {
	for i := range recs {
		r := &recs[i]
		if strings.HasPrefix(strings.ToLower(r.Model), "audit:") {
			continue
		}
		if r.Ticker != ticker {
			continue
		}
		if runDate != "" && r.RunDate != runDate {
			continue
		}
		if horizonDays > 0 && r.HorizonDays != horizonDays {
			continue
		}
		return r
	}
	for i := range recs {
		r := &recs[i]
		if strings.HasPrefix(strings.ToLower(r.Model), "audit:") {
			continue
		}
		if r.Ticker == ticker {
			return r
		}
	}
	return nil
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

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "..."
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
