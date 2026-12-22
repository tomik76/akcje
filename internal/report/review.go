package report

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/tomik76/akcje/internal/collector"
	"github.com/tomik76/akcje/internal/models"
)

// ReviewInput bundles the full raw evidence and LLM outputs from one run
// so a stronger reviewing model can audit weak spots and blind spots.
type ReviewInput struct {
	AsOfDate      string
	RunTime       string
	DueDate       string
	HorizonDays   int
	HorizonTag    string
	HorizonLabel  string
	ModelLabel    string
	Market        models.MarketContext
	WorldNews     []models.SourceDocument
	Results       []models.AnalysisResult
	Prices        map[string]*collector.PriceSnapshot
	NewsByTicker  map[string][]models.SourceDocument
	ModelByTicker map[string]string
}

// WriteReviewReport generates a self-contained Markdown audit report inside dir.
func WriteReviewReport(dir string, in ReviewInput) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create reports dir %q: %w", dir, err)
	}

	stamp := strings.ReplaceAll(in.RunTime, ":", "")
	if len(stamp) != 6 {
		stamp = "000000"
	}
	base := fmt.Sprintf("%s_%s_%s_review", in.AsOfDate, in.HorizonTag, stamp)
	fileName := base + ".md"
	fullPath := filepath.Join(dir, fileName)
	for suffix := 2; fileExists(fullPath); suffix++ {
		fileName = fmt.Sprintf("%s-%d.md", base, suffix)
		fullPath = filepath.Join(dir, fileName)
	}

	content := buildMarkdown(in)
	if err := writeAtomic(fullPath, []byte(content)); err != nil {
		return "", err
	}
	return fullPath, nil
}

// ListReviewFiles lists saved *.md review reports in dir, newest first.
func ListReviewFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read reports dir %q: %w", dir, err)
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		files = append(files, e.Name())
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i] > files[j]
	})
	return files, nil
}

// ReadReviewFile safely reads one Markdown review report from dir.
func ReadReviewFile(dir, fileName string) (string, error) {
	clean := strings.TrimSpace(fileName)
	if clean == "" ||
		filepath.Base(clean) != clean ||
		strings.ContainsAny(clean, `/\`) ||
		strings.Contains(clean, "..") ||
		!strings.HasSuffix(strings.ToLower(clean), ".md") {
		return "", fmt.Errorf("nieprawidłowa nazwa pliku raportu")
	}
	data, err := os.ReadFile(filepath.Join(dir, clean))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func buildMarkdown(in ReviewInput) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# Raport do szerszej oceny AI — akcje (%s | %s)\n\n", in.AsOfDate, in.HorizonLabel)
	b.WriteString("> **Instrukcja dla recenzenta (Gemini):**\n")
	b.WriteString("> Przeanalizuj krytycznie poniższe wyniki wygenerowane przez słabszy model.\n")
	b.WriteString("> 1. Wskaż konflikty logiczne między surowymi danymi (XBRL, Form 4, 8-K, newsy spółek, newsy ze świata/konflikty, stopy % / VIX) a oceną modelu.\n")
	b.WriteString("> 2. Sprawdź ryzyka geopolityczne, cła, kontrolę eksportu, szoki surowcowe, M&A/rozwodnienie oraz ukrytą koncentrację na motywie AI.\n")
	b.WriteString("> 3. Wyłap przeszacowane prawdopodobieństwa, przestarzałe raporty finansowe, wiersze `fallback:` oraz gonienie rajdu / łapanie spadającego noża.\n")
	b.WriteString("> 4. Na końcu zwróć **gotowy blok JSON** do wklejenia w zakładce `Raport do oceny AI` w aplikacji `akcje`:\n")
	fmt.Fprintf(&b, "> `{\"source_model\":\"audit:gemini-review\",\"run_date\":\"%s\",\"horizon_days\":%d,\"updates\":[{\"ticker\":\"VST\",\"prob_up\":0.56,\"total_score\":60.0,\"confidence\":\"medium\",\"summary\":\"...\",\"key_drivers\":[\"...\"],\"key_risks\":[\"...\"]}]}`\n\n",
		in.AsOfDate, in.HorizonDays)

	b.WriteString("## 1. Metadane biegu\n")
	fmt.Fprintf(&b, "- **Data i godzina (UTC):** %s %s\n", in.AsOfDate, in.RunTime)
	fmt.Fprintf(&b, "- **Horyzont prognozy:** %s (`%s`, %d dni kalendarzowych) → termin oceny: `%s`\n",
		in.HorizonLabel, in.HorizonTag, in.HorizonDays, in.DueDate)
	fmt.Fprintf(&b, "- **Model bazowy:** `%s`\n", in.ModelLabel)
	fmt.Fprintf(&b, "- **Liczba spółek:** %d\n\n", len(in.Results))

	b.WriteString("## 2. Środowisko makroekonomiczne\n")
	if strings.TrimSpace(in.Market.MacroSummary) != "" {
		fmt.Fprintf(&b, "- %s\n\n", in.Market.MacroSummary)
	} else {
		b.WriteString("- Brak danych makro.\n\n")
	}

	b.WriteString("## 3. Wiadomości ze świata, konflikty i geopolityka (ostatnie 7 dni)\n")
	if len(in.WorldNews) == 0 {
		b.WriteString("- Brak pobranych nagłówków ze świata.\n\n")
	} else {
		for _, doc := range in.WorldNews {
			dateStr := "recent"
			if !doc.PublishedAt.IsZero() {
				dateStr = doc.PublishedAt.Format("2006-01-02")
			}
			if doc.URL != "" {
				fmt.Fprintf(&b, "- [%s | %s] [%s](%s)\n", dateStr, doc.Content, doc.Title, doc.URL)
			} else {
				fmt.Fprintf(&b, "- [%s | %s] %s\n", dateStr, doc.Content, doc.Title)
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## 4. Tabela rankingowa\n\n")
	b.WriteString("| Ticker | Cena | 4T % | Od szczytu 3M | Wynik | Szansa ↑ | Fund | Insdr | Kat | Sent | Makro | Netto F4 | Pewność | Model |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---|\n")
	for _, r := range in.Results {
		t := r.Company.Ticker
		priceStr, chgStr, distStr := "-", "-", "-"
		if ps := in.Prices[t]; ps != nil {
			priceStr = fmt.Sprintf("$%.2f", ps.Price)
			chgStr = fmt.Sprintf("%+.1f%%", ps.Return4WPct)
			distStr = fmt.Sprintf("%+.1f%%", ps.DistFrom3MHighPct)
		}
		netF4 := "$0"
		if r.Insider != nil {
			netF4 = formatUSD(r.Insider.NetValueUSD)
		}
		mdl := in.ModelByTicker[t]
		if mdl == "" {
			mdl = in.ModelLabel
		}
		fmt.Fprintf(&b, "| **%s** | %s | %s | %s | %.1f | %.1f%% | %.1f | %.1f | %.1f | %.1f | %.1f | %s | %s | `%s` |\n",
			t, priceStr, chgStr, distStr,
			r.Score.TotalScore, r.Forecast.ProbUp*100,
			r.Score.Fundamentals, r.Score.InsiderFlow, r.Score.Catalysts, r.Score.Sentiment, r.Score.MacroFit,
			netF4, r.Forecast.Confidence, mdl,
		)
	}
	b.WriteString("\n")

	b.WriteString("## 5. Automatyczne czerwone flagi (wstępne słabe punkty)\n")
	flags := buildRedFlags(in)
	if len(flags) == 0 {
		b.WriteString("- Brak automatycznie wykrytych niespójności — mimo to sprawdź kontekst geopolityczny i jakościowy poniżej.\n\n")
	} else {
		for _, fl := range flags {
			fmt.Fprintf(&b, "- %s\n", fl)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 6. Surowe dane i ocena bazowa per spółka\n\n")
	for _, r := range in.Results {
		t := r.Company.Ticker
		mdl := in.ModelByTicker[t]
		if mdl == "" {
			mdl = in.ModelLabel
		}
		fmt.Fprintf(&b, "### %s — %s (%s | %s | %s)\n", t, r.Company.Name, r.Company.Exchange, r.Company.Sector, r.Company.Theme)
		fmt.Fprintf(&b, "- **Ocena bazowa (`%s`):** Wynik **%.1f** | Szansa ↑ **%.1f%%** / ↓ **%.1f%%** | Pewność: `%s`\n",
			mdl, r.Score.TotalScore, r.Forecast.ProbUp*100, r.Forecast.ProbDown*100, r.Forecast.Confidence)
		fmt.Fprintf(&b, "- **Sub-score'y:** Fund `%.1f` | Insider `%.1f` | Katalizatory `%.1f` | Sentyment `%.1f` | MakroFit `%.1f`\n",
			r.Score.Fundamentals, r.Score.InsiderFlow, r.Score.Catalysts, r.Score.Sentiment, r.Score.MacroFit)
		if ps := in.Prices[t]; ps != nil {
			fmt.Fprintf(&b, "- **Cena:** $%.2f (stan %s) | 4T: `%+.1f%%` | Do szczytu 3M: `%+.1f%%`\n",
				ps.Price, ps.AsOfDate, ps.Return4WPct, ps.DistFrom3MHighPct)
		}
		if r.Financials != nil {
			f := r.Financials
			fmt.Fprintf(&b, "- **XBRL (koniec okresu %s):** Przychody %s (%+.1f%% r/r) | Marża op. %.1f%% | EPS $%.2f | Gotówka %s | Dług LT %s\n",
				f.PeriodEnd, formatUSD(f.Revenue), f.RevenueYoYPct, f.OperatingMargin, f.DilutedEPS,
				formatUSD(f.CashAndEquiv), formatUSD(f.LongTermDebt))
		} else {
			b.WriteString("- **XBRL:** niedostępne.\n")
		}
		if r.Insider != nil {
			ins := r.Insider
			fmt.Fprintf(&b, "- **Form 4 (%dd, przeskanowane %d XML):** Kupna P: %d (%d os., %s) | Sprzedaże S: %d (%d os., %s) | Netto: %s\n",
				ins.LookbackDays, ins.FilingsScanned,
				ins.BuysCount, ins.DistinctBuyers, formatUSD(ins.BuyValueUSD),
				ins.SellsCount, ins.DistinctSellers, formatUSD(ins.SellValueUSD),
				formatUSD(ins.NetValueUSD))
		}
		fmt.Fprintf(&b, "- **Podsumowanie modelu bazowego:** %s\n", r.Summary)
		if len(r.Forecast.KeyDrivers) > 0 {
			fmt.Fprintf(&b, "- **Czynniki wzrostu:** %s\n", strings.Join(r.Forecast.KeyDrivers, " | "))
		}
		if len(r.Forecast.KeyRisks) > 0 {
			fmt.Fprintf(&b, "- **Ryzyka:** %s\n", strings.Join(r.Forecast.KeyRisks, " | "))
		}
		if len(r.LatestFilings) > 0 {
			var fParts []string
			for _, f := range r.LatestFilings {
				items := ""
				if len(f.Items) > 0 {
					items = "[" + strings.Join(f.Items, ",") + "]"
				}
				fParts = append(fParts, fmt.Sprintf("%s %s%s", f.Form, f.FilingDate, items))
			}
			fmt.Fprintf(&b, "- **Ostatnie filingi SEC:** %s\n", strings.Join(fParts, "; "))
		}
		if news := in.NewsByTicker[t]; len(news) > 0 {
			b.WriteString("- **Newsy spółki (14 dni):**\n")
			for _, doc := range news {
				d := "recent"
				if !doc.PublishedAt.IsZero() {
					d = doc.PublishedAt.Format("2006-01-02")
				}
				fmt.Fprintf(&b, "  - [%s | %s] %s\n", d, doc.Content, doc.Title)
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("---\n_Raport wygenerowany automatycznie przez `akcje` (charakter wyłącznie analityczny, nie jest poradą inwestycyjną)._\n")
	return b.String()
}

func buildRedFlags(in ReviewInput) []string {
	var flags []string
	now, _ := time.Parse("2006-01-02", in.AsOfDate)

	var fallbackTickers []string
	sectorCounts := make(map[string]int)
	aiThemeCount := 0
	allBullish := len(in.Results) >= 5

	for _, r := range in.Results {
		t := r.Company.Ticker
		if strings.HasPrefix(in.ModelByTicker[t], "fallback:") {
			fallbackTickers = append(fallbackTickers, t)
		}
		sec := strings.TrimSpace(r.Company.Sector)
		if sec != "" {
			sectorCounts[sec]++
		}
		if isAITheme(r.Company.Sector + " " + r.Company.Theme) {
			aiThemeCount++
		}
		if r.Forecast.ProbUp < 0.55 {
			allBullish = false
		}
	}

	if len(fallbackTickers) > 0 {
		flags = append(flags, fmt.Sprintf("**Brak odpowiedzi LLM (fallback na 50.0):** %s", strings.Join(fallbackTickers, ", ")))
	}
	if allBullish {
		flags = append(flags, "**Systemowy optymizm modelu:** wszystkie spółki na liście dostały szansę ↑ >= 55%.")
	}
	if in.Market.TenYearYield >= 4.8 {
		flags = append(flags, fmt.Sprintf("**Presja stóp procentowych:** rentowność 10Y wynosi **%.2f%%** — spółki growth/zadłużone mogą być wrażliwe na wyceny.", in.Market.TenYearYield))
	}
	if in.Market.VIXLevel >= 25 {
		flags = append(flags, fmt.Sprintf("**Podwyższona zmienność (VIX %.2f):** wyższe ryzyko szumu cenowego, zwłaszcza w krótkich horyzontach.", in.Market.VIXLevel))
	}
	if len(in.Results) >= 3 {
		for sec, cnt := range sectorCounts {
			if float64(cnt)/float64(len(in.Results)) >= 0.4 {
				flags = append(flags, fmt.Sprintf("**Koncentracja sektorowa:** `%s` stanowi %d/%d spółek na liście (wysoka korelacja ryzyka).", sec, cnt, len(in.Results)))
			}
		}
		if float64(aiThemeCount)/float64(len(in.Results)) >= 0.4 {
			flags = append(flags, fmt.Sprintf("**Ukryta koncentracja motywu AI/chmura/chipy:** **%d/%d** spółek zależy od cyklu CapEx AI i regulacji USA.", aiThemeCount, len(in.Results)))
		}
	}

	for _, r := range in.Results {
		t := r.Company.Ticker
		if r.Financials == nil {
			flags = append(flags, fmt.Sprintf("**%s:** brak danych kwartalnych XBRL (fundamenty ustawione neutralnie).", t))
		} else {
			if r.Financials.Revenue <= 0 {
				flags = append(flags, fmt.Sprintf("**%s:** podejrzenie błędu XBRL — przychody `<= $0`.", t))
			} else if r.Financials.OperatingMargin == 0 {
				flags = append(flags, fmt.Sprintf("**%s:** podejrzenie błędu XBRL — marża operacyjna wynosi dokładnie `0.0%%`.", t))
			}
			if pe, err := time.Parse("2006-01-02", r.Financials.PeriodEnd); err == nil && !now.IsZero() {
				if age := int(now.Sub(pe).Hours() / 24); age > 135 {
					flags = append(flags, fmt.Sprintf("**%s:** potencjalnie stary raport XBRL (koniec okresu %s, %d dni temu).", t, r.Financials.PeriodEnd, age))
				}
			}
			if r.Financials.OperatingMargin < 0 && r.Score.TotalScore >= 65 {
				flags = append(flags, fmt.Sprintf("**%s:** wysoki wynik (%.1f) mimo ujemnej marży operacyjnej (%.1f%%).", t, r.Score.TotalScore, r.Financials.OperatingMargin))
			}
		}

		if (r.Forecast.ProbUp >= 0.65 || r.Forecast.ProbUp <= 0.35) && r.Forecast.Confidence != "high" {
			flags = append(flags, fmt.Sprintf("**%s:** skrajne prawdopodobieństwo (↑ %.1f%%) przy pewności `%s`.", t, r.Forecast.ProbUp*100, r.Forecast.Confidence))
		}

		if ps := in.Prices[t]; ps != nil {
			if ps.Return4WPct <= -10 && r.Score.Sentiment >= 70 {
				flags = append(flags, fmt.Sprintf("**%s:** kurs spadł `%+.1f%%` w 4T przy optymistycznym sentymencie (%.1f) — ryzyko „łapania spadającego noża”.", t, ps.Return4WPct, r.Score.Sentiment))
			}
			if ps.Return4WPct >= 25 {
				flags = append(flags, fmt.Sprintf("**%s:** silny rajd `%+.1f%%` w 4T — sprawdź ryzyko realizacji zysków / przegrzania.", t, ps.Return4WPct))
			} else if ps.Return4WPct >= 20 && r.Score.Catalysts >= 70 {
				flags = append(flags, fmt.Sprintf("**%s:** silny rajd `%+.1f%%` w 4T przy wysokich katalizatorach (%.1f) — sprawdź ryzyko realizacji zysków.", t, ps.Return4WPct, r.Score.Catalysts))
			}
		}

		if r.Insider != nil && r.Insider.NetValueUSD >= 1_000_000 && r.Score.Sentiment < 50 && r.Score.Catalysts < 50 {
			flags = append(flags, fmt.Sprintf("**%s:** duże zakupy insiderów (%s), ale LLM dał ostrożny sentyment (%.1f) i katalizatory (%.1f).",
				t, formatUSD(r.Insider.NetValueUSD), r.Score.Sentiment, r.Score.Catalysts))
		}
	}

	return flags
}

func isAITheme(text string) bool {
	low := strings.ToLower(text)
	fields := strings.FieldsFunc(low, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	tokens := map[string]bool{
		"ai": true, "chip": true, "chips": true, "silicon": true,
		"semiconductor": true, "semiconductors": true, "hbm": true,
		"cyber": true, "cybersecurity": true, "cloud": true, "datacenter": true,
	}
	for _, f := range fields {
		if tokens[f] {
			return true
		}
	}
	return strings.Contains(low, "data center") || strings.Contains(low, "data-center")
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

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".review-*.tmp")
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

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
