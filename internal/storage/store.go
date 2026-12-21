package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PredictionRecord stores one company's prediction snapshot in its own JSON file.
type PredictionRecord struct {
	FileName     string   `json:"file_name,omitempty"`
	RunDate      string   `json:"run_date"`
	RunTime      string   `json:"run_time,omitempty"` // HH:MM:SS UTC
	HorizonDays  int      `json:"horizon_days"`
	HorizonTag   string   `json:"horizon_tag,omitempty"`   // "1d", "1w", "2w", "4w", "8w"
	HorizonLabel string   `json:"horizon_label,omitempty"` // Polish display label
	DueDate      string   `json:"due_date"`
	Ticker       string   `json:"ticker"`
	CompanyName  string   `json:"company_name,omitempty"`
	Model        string   `json:"model"`
	EntryPrice   float64  `json:"entry_price"`
	TotalScore   float64  `json:"total_score"`
	ProbUp       float64  `json:"prob_up"`
	ProbDown     float64  `json:"prob_down"`
	Confidence   string   `json:"confidence"`
	Summary      string   `json:"summary,omitempty"`
	KeyDrivers   []string `json:"key_drivers,omitempty"`
	KeyRisks     []string `json:"key_risks,omitempty"`
	Sources      []string `json:"sources,omitempty"`

	Graded     bool    `json:"graded"`
	GradedDate string  `json:"graded_date,omitempty"`
	ExitPrice  float64 `json:"exit_price,omitempty"`
	ReturnPct  float64 `json:"return_pct,omitempty"`
	OutcomeUp  bool    `json:"outcome_up,omitempty"`
	BrierScore float64 `json:"brier_score,omitempty"`
}

// GradeReport summarizes calibration metrics across all graded prediction files.
type GradeReport struct {
	NewlyGraded         int
	PendingCount        int
	TotalGraded         int
	HitRatePct          float64
	AvgBrier            float64
	AvgReturnUpCallsPct float64
	NewlyGradedRows     []PredictionRecord
}

// PriceLookupFn returns the closing price and ISO date on or after targetDate.
type PriceLookupFn func(ctx context.Context, ticker, targetDate string) (price float64, actualDate string, err error)

// SaveSeparate writes each prediction to its own unique JSON file in dir.
// Filename pattern: <RunDate>_<HorizonTag>_<TICKER>_<HHMMSS>.json
func SaveSeparate(dir string, recs []PredictionRecord) ([]string, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create predictions dir %q: %w", dir, err)
	}

	paths := make([]string, 0, len(recs))
	for _, r := range recs {
		r.Ticker = strings.ToUpper(strings.TrimSpace(r.Ticker))
		tag := strings.TrimSpace(r.HorizonTag)
		if tag == "" {
			tag = fmt.Sprintf("%dd", r.HorizonDays)
			r.HorizonTag = tag
		}
		stamp := strings.ReplaceAll(r.RunTime, ":", "")
		if len(stamp) != 6 {
			stamp = "000000"
		}
		safeTicker := sanitizeFileToken(r.Ticker)
		base := fmt.Sprintf("%s_%s_%s_%s", r.RunDate, sanitizeFileToken(tag), safeTicker, stamp)

		fileName := base + ".json"
		fullPath := filepath.Join(dir, fileName)
		for suffix := 2; fileExists(fullPath); suffix++ {
			fileName = fmt.Sprintf("%s-%d.json", base, suffix)
			fullPath = filepath.Join(dir, fileName)
		}
		r.FileName = fileName

		if err := writeRecordAtomic(fullPath, r); err != nil {
			return paths, err
		}
		paths = append(paths, fullPath)
	}
	return paths, nil
}

// LoadDir loads every *.json prediction file from dir, sorted newest first.
func LoadDir(dir string) ([]PredictionRecord, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read predictions dir %q: %w", dir, err)
	}

	var recs []PredictionRecord
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		fullPath := filepath.Join(dir, e.Name())
		r, err := readRecordFile(fullPath)
		if err != nil {
			continue
		}
		if r.FileName == "" {
			r.FileName = e.Name()
		}
		if r.HorizonDays <= 0 {
			r.HorizonDays = 28
		}
		if r.HorizonTag == "" {
			r.HorizonTag = fmt.Sprintf("%dd", r.HorizonDays)
		}
		recs = append(recs, r)
	}

	sort.Slice(recs, func(i, j int) bool {
		if recs[i].RunDate != recs[j].RunDate {
			return recs[i].RunDate > recs[j].RunDate
		}
		if recs[i].RunTime != recs[j].RunTime {
			return recs[i].RunTime > recs[j].RunTime
		}
		return recs[i].FileName > recs[j].FileName
	})
	return recs, nil
}

// ReadFile safely reads one prediction JSON file inside dir (prevents path traversal).
func ReadFile(dir, fileName string) (PredictionRecord, error) {
	clean := strings.TrimSpace(fileName)
	if clean == "" ||
		filepath.Base(clean) != clean ||
		strings.ContainsAny(clean, `/\`) ||
		strings.Contains(clean, "..") ||
		!strings.HasSuffix(strings.ToLower(clean), ".json") {
		return PredictionRecord{}, fmt.Errorf("nieprawidłowa nazwa pliku prognozy")
	}
	return readRecordFile(filepath.Join(dir, clean))
}

// GradeDue resolves all ungraded prediction files in dir whose DueDate <= asOfDate,
// updating each resolved file individually.
func GradeDue(ctx context.Context, dir, asOfDate string, lookup PriceLookupFn) (GradeReport, error) {
	recs, err := LoadDir(dir)
	if err != nil {
		return GradeReport{}, err
	}

	var report GradeReport
	for i := range recs {
		r := &recs[i]
		if r.Graded {
			continue
		}
		if r.DueDate > asOfDate || r.EntryPrice <= 0 {
			report.PendingCount++
			continue
		}

		exitPrice, actualDate, err := lookup(ctx, r.Ticker, r.DueDate)
		if err != nil || exitPrice <= 0 {
			report.PendingCount++
			continue
		}

		retPct := ((exitPrice - r.EntryPrice) / r.EntryPrice) * 100.0
		outcomeUp := exitPrice > r.EntryPrice
		y := 0.0
		if outcomeUp {
			y = 1.0
		}
		brier := (r.ProbUp - y) * (r.ProbUp - y)

		r.Graded = true
		r.GradedDate = actualDate
		r.ExitPrice = exitPrice
		r.ReturnPct = retPct
		r.OutcomeUp = outcomeUp
		r.BrierScore = brier

		fullPath := filepath.Join(dir, r.FileName)
		if err := writeRecordAtomic(fullPath, *r); err != nil {
			return GradeReport{}, err
		}

		report.NewlyGraded++
		report.NewlyGradedRows = append(report.NewlyGradedRows, *r)
	}

	var hits, upCalls int
	var sumBrier, sumUpRet float64
	for _, r := range recs {
		if !r.Graded {
			continue
		}
		report.TotalGraded++
		sumBrier += r.BrierScore
		predUp := r.ProbUp >= 0.5
		if predUp == r.OutcomeUp {
			hits++
		}
		if predUp {
			upCalls++
			sumUpRet += r.ReturnPct
		}
	}
	if report.TotalGraded > 0 {
		report.HitRatePct = (float64(hits) / float64(report.TotalGraded)) * 100.0
		report.AvgBrier = sumBrier / float64(report.TotalGraded)
	}
	if upCalls > 0 {
		report.AvgReturnUpCallsPct = sumUpRet / float64(upCalls)
	}

	return report, nil
}

func readRecordFile(path string) (PredictionRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PredictionRecord{}, err
	}
	var r PredictionRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return PredictionRecord{}, err
	}
	return r, nil
}

func writeRecordAtomic(path string, r PredictionRecord) error {
	dir := filepath.Dir(path)
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal prediction %s: %w", r.Ticker, err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".pred-*.tmp")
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

func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "ITEM"
	}
	return b.String()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
