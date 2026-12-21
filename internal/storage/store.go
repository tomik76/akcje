package storage

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PredictionRecord stores one company's 4-week forecast snapshot and eventual outcome.
type PredictionRecord struct {
	RunDate    string  `json:"run_date"`
	DueDate    string  `json:"due_date"`
	Ticker     string  `json:"ticker"`
	Model      string  `json:"model"`
	EntryPrice float64 `json:"entry_price"`
	TotalScore float64 `json:"total_score"`
	ProbUp     float64 `json:"prob_up"`
	ProbDown   float64 `json:"prob_down"`
	Confidence string  `json:"confidence"`

	Graded     bool    `json:"graded"`
	GradedDate string  `json:"graded_date,omitempty"`
	ExitPrice  float64 `json:"exit_price,omitempty"`
	ReturnPct  float64 `json:"return_pct,omitempty"`
	OutcomeUp  bool    `json:"outcome_up,omitempty"`
	BrierScore float64 `json:"brier_score,omitempty"`
}

// GradeReport summarizes calibration metrics across all graded predictions.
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

// Load reads all records from a JSONL ledger file (returns empty slice if missing).
func Load(path string) ([]PredictionRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("open ledger %q: %w", path, err)
	}
	defer f.Close()

	var recs []PredictionRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var r PredictionRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("parse ledger %q line %d: %w", path, lineNum, err)
		}
		recs = append(recs, r)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read ledger %q: %w", path, err)
	}
	return recs, nil
}

// SaveAll writes records atomically to a JSONL file.
func SaveAll(path string, recs []PredictionRecord) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create ledger dir %q: %w", dir, err)
		}
	}

	tmpDir := dir
	if tmpDir == "" {
		tmpDir = "."
	}
	tmp, err := os.CreateTemp(tmpDir, ".predictions-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp ledger: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()

	for _, r := range recs {
		data, err := json.Marshal(r)
		if err != nil {
			tmp.Close()
			return fmt.Errorf("marshal prediction %s: %w", r.Ticker, err)
		}
		if _, err := tmp.Write(append(data, '\n')); err != nil {
			tmp.Close()
			return fmt.Errorf("write temp ledger: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp ledger: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace ledger %q: %w", path, err)
	}
	cleanup = false
	return nil
}

// Upsert appends new records or replaces ungraded entries matching (RunDate, Ticker).
func Upsert(path string, incoming []PredictionRecord) (int, error) {
	if len(incoming) == 0 {
		return 0, nil
	}
	recs, err := Load(path)
	if err != nil {
		return 0, err
	}

	index := make(map[string]int, len(recs))
	for i, r := range recs {
		index[recordKey(r.RunDate, r.Ticker)] = i
	}

	written := 0
	for _, nr := range incoming {
		nr.Ticker = strings.ToUpper(strings.TrimSpace(nr.Ticker))
		key := recordKey(nr.RunDate, nr.Ticker)
		if idx, exists := index[key]; exists {
			if recs[idx].Graded {
				continue
			}
			recs[idx] = nr
			written++
		} else {
			index[key] = len(recs)
			recs = append(recs, nr)
			written++
		}
	}

	if err := SaveAll(path, recs); err != nil {
		return 0, err
	}
	return written, nil
}

// GradeDue resolves ungraded records whose DueDate <= asOfDate and computes
// hit rate and Brier score across all graded predictions in the ledger.
func GradeDue(ctx context.Context, path, asOfDate string, lookup PriceLookupFn) (GradeReport, error) {
	recs, err := Load(path)
	if err != nil {
		return GradeReport{}, err
	}

	var report GradeReport
	changed := false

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

		report.NewlyGraded++
		report.NewlyGradedRows = append(report.NewlyGradedRows, *r)
		changed = true
	}

	if changed {
		if err := SaveAll(path, recs); err != nil {
			return GradeReport{}, err
		}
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

func recordKey(runDate, ticker string) string {
	return runDate + "|" + strings.ToUpper(strings.TrimSpace(ticker))
}
