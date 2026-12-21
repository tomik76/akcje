package collector

import (
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tomik76/akcje/internal/models"
)

const (
	maxForm4Bytes   = 2 << 20 // 2 MiB
	maxSnippetBytes = 1 << 20 // 1 MiB download cap before stripping HTML
)

var (
	reScript = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	reStyle  = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	reTag    = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpace  = regexp.MustCompile(`\s+`)
)

type ownershipDocument struct {
	ReportingOwners []struct {
		ID struct {
			Name string `xml:"rptOwnerName"`
		} `xml:"reportingOwnerId"`
		Relationship struct {
			IsDirector        string `xml:"isDirector"`
			IsOfficer         string `xml:"isOfficer"`
			IsTenPercentOwner string `xml:"isTenPercentOwner"`
			OfficerTitle      string `xml:"officerTitle"`
		} `xml:"reportingOwnerRelationship"`
	} `xml:"reportingOwner"`
	NonDerivativeTable struct {
		Transactions []struct {
			Date struct {
				Value string `xml:"value"`
			} `xml:"transactionDate"`
			Coding struct {
				Code string `xml:"transactionCode"`
			} `xml:"transactionCoding"`
			Amounts struct {
				Shares struct {
					Value string `xml:"value"`
				} `xml:"transactionShares"`
				Price struct {
					Value string `xml:"value"`
				} `xml:"transactionPricePerShare"`
			} `xml:"transactionAmounts"`
		} `xml:"nonDerivativeTransaction"`
	} `xml:"nonDerivativeTable"`
}

// FetchForm4Summary parses raw Form 4 XML filings within lookbackDays and summarizes
// open-market purchases ("P") and sales ("S").
func (c *EDGARClient) FetchForm4Summary(ctx context.Context, filings []models.SECFiling, lookbackDays int) (*models.InsiderSummary, error) {
	summary := &models.InsiderSummary{
		LookbackDays: lookbackDays,
	}
	if len(filings) == 0 {
		return summary, nil
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -lookbackDays).Format("2006-01-02")
	buyers := make(map[string]struct{})
	sellers := make(map[string]struct{})

	for _, f := range filings {
		if f.Form != "4" || f.FilingDate < cutoff {
			continue
		}
		rawURL := rawForm4XMLURL(f)
		if rawURL == "" {
			continue
		}

		data, err := c.getBytes(ctx, rawURL, maxForm4Bytes, "application/xml, text/xml, */*")
		if err != nil {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			continue
		}
		// Skip if SEC returned an HTML error or XSLT page instead of raw XML.
		trimmed := strings.TrimSpace(string(data))
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
			continue
		}

		var doc ownershipDocument
		if err := xml.Unmarshal(data, &doc); err != nil {
			continue
		}
		summary.FilingsScanned++

		ownerName := "Unknown"
		role := "Insider"
		if len(doc.ReportingOwners) > 0 {
			o := doc.ReportingOwners[0]
			if name := strings.TrimSpace(o.ID.Name); name != "" {
				ownerName = name
			}
			role = formatInsiderRole(
				o.Relationship.IsOfficer,
				o.Relationship.OfficerTitle,
				o.Relationship.IsDirector,
				o.Relationship.IsTenPercentOwner,
			)
		}
		ownerKey := strings.ToUpper(ownerName)

		for _, tx := range doc.NonDerivativeTable.Transactions {
			code := strings.ToUpper(strings.TrimSpace(tx.Coding.Code))
			if code != "P" && code != "S" {
				continue
			}
			shares := parseXMLFloat(tx.Amounts.Shares.Value)
			price := parseXMLFloat(tx.Amounts.Price.Value)
			if shares <= 0 || price <= 0 {
				continue
			}
			val := shares * price

			switch code {
			case "P":
				summary.BuysCount++
				summary.BuyValueUSD += val
				buyers[ownerKey] = struct{}{}
			case "S":
				summary.SellsCount++
				summary.SellValueUSD += val
				sellers[ownerKey] = struct{}{}
			}

			if len(summary.NotableTrades) < 5 {
				summary.NotableTrades = append(summary.NotableTrades, models.InsiderTransaction{
					OwnerName:       ownerName,
					Role:            role,
					TransactionDate: strings.TrimSpace(tx.Date.Value),
					Code:            code,
					Shares:          shares,
					Price:           price,
					ValueUSD:        val,
				})
			}
		}
	}

	summary.DistinctBuyers = len(buyers)
	summary.DistinctSellers = len(sellers)
	summary.NetValueUSD = summary.BuyValueUSD - summary.SellValueUSD
	return summary, nil
}

// FetchFilingSnippet downloads an HTML/text SEC filing (e.g. latest 8-K), strips markup,
// and returns up to maxChars runes of clean text for LLM analysis.
func (c *EDGARClient) FetchFilingSnippet(ctx context.Context, rawURL string, maxChars int) (string, error) {
	if strings.TrimSpace(rawURL) == "" || maxChars <= 0 {
		return "", nil
	}
	data, err := c.getBytes(ctx, rawURL, maxSnippetBytes, "text/html, text/plain, */*")
	if err != nil {
		return "", err
	}

	clean := stripHTML(string(data))
	runes := []rune(clean)
	if len(runes) > maxChars {
		clean = string(runes[:maxChars])
	}
	return clean, nil
}

func (c *EDGARClient) getBytes(ctx context.Context, url string, maxBytes int64, accept string) ([]byte, error) {
	if err := c.waitTurn(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", accept)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

// rawForm4XMLURL strips XSLT viewer prefixes like "xslF345X05/" so EDGAR serves raw XML.
func rawForm4XMLURL(f models.SECFiling) string {
	doc := strings.TrimSpace(strings.ReplaceAll(f.PrimaryDocument, "\\", "/"))
	base := path.Base(doc)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	cikNoZeros := strings.TrimLeft(f.CIK, "0")
	if cikNoZeros == "" {
		return ""
	}
	accnNoDash := strings.ReplaceAll(f.AccessionNumber, "-", "")
	return fmt.Sprintf(archiveURLTemplate, cikNoZeros, accnNoDash, base)
}

func formatInsiderRole(isOfficer, officerTitle, isDirector, isTenPct string) string {
	var roles []string
	if isXMLTrue(isOfficer) {
		if t := strings.TrimSpace(officerTitle); t != "" {
			roles = append(roles, t)
		} else {
			roles = append(roles, "Officer")
		}
	}
	if isXMLTrue(isDirector) {
		roles = append(roles, "Director")
	}
	if isXMLTrue(isTenPct) {
		roles = append(roles, "10% Owner")
	}
	if len(roles) == 0 {
		return "Insider"
	}
	return strings.Join(roles, ", ")
}

func isXMLTrue(s string) bool {
	v := strings.TrimSpace(s)
	return v == "1" || strings.EqualFold(v, "true")
}

func parseXMLFloat(s string) float64 {
	clean := strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if clean == "" {
		return 0
	}
	val, err := strconv.ParseFloat(clean, 64)
	if err != nil {
		return 0
	}
	return val
}

func stripHTML(raw string) string {
	s := reScript.ReplaceAllString(raw, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = reSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}
