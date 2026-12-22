package collector

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tomik76/akcje/internal/models"
)

const (
	yahooRSSFmt  = "https://feeds.finance.yahoo.com/rss/2.0/headline?s=%s&region=US&lang=en-US"
	googleRSSFmt = "https://news.google.com/rss/search?q=%s&hl=en-US&gl=US&ceid=US:en"
	maxRSSBytes  = 2 << 20
)

var reOptionChainNoise = regexp.MustCompile(`(?i)\b[a-z]{1,5}\d{6}[cp]\d{5,8}\b|\b(call|put)\s*\(|\boptions?\s+chain\b|\binteractive stock chart\b|\bstock options\b|\bstock price, news, quote and history\b`)

var worldFeeds = []struct {
	Name string
	URL  string
}{
	{Name: "BBC World", URL: "https://feeds.bbci.co.uk/news/world/rss.xml"},
	{Name: "BBC Business", URL: "https://feeds.bbci.co.uk/news/business/rss.xml"},
	{Name: "Al Jazeera", URL: "https://www.aljazeera.com/xml/rss/all.xml"},
	{Name: "CNBC Top", URL: "https://www.cnbc.com/id/100003114/device/rss/rss.html"},
	{Name: "CNBC Economy", URL: "https://www.cnbc.com/id/20910258/device/rss/rss.html"},
}

var worldNoiseKeywords = []string{
	"premier league", "champions league", "manchester united", "arsenal",
	"liverpool", "chelsea", "cricket", "t20 ", "world cup", "nba ", "nfl ",
	"nhl ", "tennis", "formula 1", "oscar", "celebrity", "strictly come dancing",
	"box office", "football", "soccer", "rugby", "golf", "olympics",
}

var highImpactKeywords = []string{
	"war", "strike", "missile", "nuclear", "sanction", "tariff", "export control",
	"chip", "semiconductor", "oil", "opec", "gas", "blockade", "iran", "israel",
	"gaza", "lebanon", "russia", "ukraine", "china", "taiwan", "north korea",
	"nato", "fed ", "federal reserve", "interest rate", "inflation", "treasury",
	"yield", "recession", "gdp", "payrolls", "default", "cyberattack", "hack",
	"embargo", "ceasefire", "invasion", "military", "drone", "shipping", "red sea",
	"strait", "hormuz", "suez",
}

var medImpactKeywords = []string{
	"trade", "market", "stocks", "bond", "dollar", "euro", "yen", "ecb",
	"bank of england", "boj", "trump", "xi ", "eu ", "congress", "senate",
	"house ", "shutdown", "energy", "ai ", "regulation", "antitrust", "defense",
	"defence", "earnings", "economy", "economic", "supply chain", "commodity",
	"gold", "copper", "uranium", "lithium",
}

// NewsClient fetches recent stock and global geopolitical/macro headlines from keyless RSS feeds.
type NewsClient struct {
	httpClient *http.Client
}

// NewNewsClient creates a lightweight RSS news collector.
func NewNewsClient() *NewsClient {
	return &NewsClient{
		httpClient: &http.Client{Timeout: 12 * time.Second},
	}
}

type rssFeed struct {
	Channel struct {
		Items []struct {
			Title   string `xml:"title"`
			Link    string `xml:"link"`
			PubDate string `xml:"pubDate"`
			Source  struct {
				Name string `xml:",chardata"`
			} `xml:"source"`
		} `xml:"item"`
	} `xml:"channel"`
}

// FetchCompanyNews merges Yahoo Finance per-ticker RSS and Google News RSS headlines
// from the past 14 days, filtering out option-chain junk pages and deduplicating.
func (n *NewsClient) FetchCompanyNews(ctx context.Context, comp models.Company, maxItems int) ([]models.SourceDocument, error) {
	if maxItems <= 0 {
		maxItems = 8
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -14)

	var combined []models.SourceDocument
	var errs []string

	yahooURL := fmt.Sprintf(yahooRSSFmt, url.QueryEscape(comp.Ticker))
	if docs, err := n.fetchRSS(ctx, yahooURL, "Yahoo Finance", "news", cutoff); err == nil {
		for _, d := range docs {
			if isCompanyNewsNoise(d.Title) {
				continue
			}
			combined = append(combined, d)
		}
	} else {
		errs = append(errs, "yahoo: "+err.Error())
	}

	query := fmt.Sprintf("(%s OR %q) stock when:14d", comp.Ticker, comp.Name)
	googleURL := fmt.Sprintf(googleRSSFmt, url.QueryEscape(query))
	if docs, err := n.fetchRSS(ctx, googleURL, "Google News", "news", cutoff); err == nil {
		for _, d := range docs {
			if isCompanyNewsNoise(d.Title) {
				continue
			}
			combined = append(combined, d)
		}
	} else {
		errs = append(errs, "google: "+err.Error())
	}

	if len(combined) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("news feeds failed for %s: %s", comp.Ticker, strings.Join(errs, "; "))
	}

	sort.Slice(combined, func(i, j int) bool {
		return combined[i].PublishedAt.After(combined[j].PublishedAt)
	})

	return dedupeAndCap(combined, maxItems), nil
}

// FetchWorldNews fetches global geopolitical, conflict, policy, trade, and macro headlines
// from the past 7 days, filtering obvious sports/entertainment noise and prioritizing
// market-moving stories.
func (n *NewsClient) FetchWorldNews(ctx context.Context, maxItems int) ([]models.SourceDocument, error) {
	if maxItems <= 0 {
		maxItems = 15
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -7)

	var combined []models.SourceDocument
	var errs []string

	for _, feed := range worldFeeds {
		docs, err := n.fetchRSS(ctx, feed.URL, feed.Name, "world", cutoff)
		if err != nil {
			errs = append(errs, feed.Name+": "+err.Error())
			continue
		}
		for _, d := range docs {
			if isWorldNoise(d.Title) {
				continue
			}
			combined = append(combined, d)
		}
	}

	if len(combined) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("world feeds failed: %s", strings.Join(errs, "; "))
	}

	sort.Slice(combined, func(i, j int) bool {
		si := worldRelevanceScore(combined[i].Title)
		sj := worldRelevanceScore(combined[j].Title)
		if si != sj {
			return si > sj
		}
		return combined[i].PublishedAt.After(combined[j].PublishedAt)
	})

	return dedupeAndCap(combined, maxItems), nil
}

func (n *NewsClient) fetchRSS(ctx context.Context, feedURL, defaultSource, sourceType string, cutoff time.Time) ([]models.SourceDocument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "application/rss+xml, application/xml, text/xml, */*")

	resp, err := n.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRSSBytes))
	if err != nil {
		return nil, err
	}

	lower := strings.ToLower(strings.TrimSpace(string(data)))
	if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
		return nil, fmt.Errorf("received HTML page instead of RSS XML")
	}

	var feed rssFeed
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, fmt.Errorf("parse RSS XML: %w", err)
	}

	docs := make([]models.SourceDocument, 0, len(feed.Channel.Items))
	for _, item := range feed.Channel.Items {
		title := strings.TrimSpace(item.Title)
		if title == "" {
			continue
		}
		pub := parseRSSDate(item.PubDate)
		if !pub.IsZero() && pub.Before(cutoff) {
			continue
		}
		publisher := strings.TrimSpace(item.Source.Name)
		if publisher == "" {
			publisher = defaultSource
		}
		docs = append(docs, models.SourceDocument{
			URL:         strings.TrimSpace(item.Link),
			Title:       title,
			SourceType:  sourceType,
			PublishedAt: pub,
			Content:     publisher,
		})
	}
	return docs, nil
}

func dedupeAndCap(items []models.SourceDocument, maxItems int) []models.SourceDocument {
	seen := make(map[string]struct{}, len(items))
	out := make([]models.SourceDocument, 0, maxItems)
	for _, doc := range items {
		key := normalizeTitleKey(doc.Title)
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, doc)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

func isCompanyNewsNoise(title string) bool {
	return reOptionChainNoise.MatchString(title)
}

func isWorldNoise(title string) bool {
	low := strings.ToLower(title)
	for _, kw := range worldNoiseKeywords {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func worldRelevanceScore(title string) int {
	low := strings.ToLower(title)
	score := 0
	for _, kw := range highImpactKeywords {
		if strings.Contains(low, kw) {
			score += 2
		}
	}
	for _, kw := range medImpactKeywords {
		if strings.Contains(low, kw) {
			score++
		}
	}
	return score
}

func parseRSSDate(raw string) time.Time {
	s := strings.TrimSpace(raw)
	layouts := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func normalizeTitleKey(title string) string {
	t := strings.TrimSpace(title)
	if idx := strings.LastIndex(t, " - "); idx > 20 {
		t = t[:idx]
	}
	return strings.ToLower(strings.TrimSpace(t))
}
