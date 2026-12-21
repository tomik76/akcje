package collector

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// NewsClient fetches recent stock headlines from keyless Yahoo Finance and Google News RSS feeds.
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
// from the past 14 days, deduplicates them, and returns up to maxItems newest stories.
func (n *NewsClient) FetchCompanyNews(ctx context.Context, comp models.Company, maxItems int) ([]models.SourceDocument, error) {
	if maxItems <= 0 {
		maxItems = 8
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -14)

	var combined []models.SourceDocument
	var errs []string

	yahooURL := fmt.Sprintf(yahooRSSFmt, url.QueryEscape(comp.Ticker))
	if docs, err := n.fetchRSS(ctx, yahooURL, "Yahoo Finance", cutoff); err == nil {
		combined = append(combined, docs...)
	} else {
		errs = append(errs, "yahoo: "+err.Error())
	}

	query := fmt.Sprintf("(%s OR %q) stock when:14d", comp.Ticker, comp.Name)
	googleURL := fmt.Sprintf(googleRSSFmt, url.QueryEscape(query))
	if docs, err := n.fetchRSS(ctx, googleURL, "Google News", cutoff); err == nil {
		combined = append(combined, docs...)
	} else {
		errs = append(errs, "google: "+err.Error())
	}

	if len(combined) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("news feeds failed for %s: %s", comp.Ticker, strings.Join(errs, "; "))
	}

	sort.Slice(combined, func(i, j int) bool {
		return combined[i].PublishedAt.After(combined[j].PublishedAt)
	})

	seen := make(map[string]struct{}, len(combined))
	out := make([]models.SourceDocument, 0, maxItems)
	for _, doc := range combined {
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

	return out, nil
}

func (n *NewsClient) fetchRSS(ctx context.Context, feedURL, defaultSource string, cutoff time.Time) ([]models.SourceDocument, error) {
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

	// Gracefully skip HTML consent or error pages (common for Google News on EU IPs).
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
			SourceType:  "news",
			PublishedAt: pub,
			Content:     publisher,
		})
	}
	return docs, nil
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
