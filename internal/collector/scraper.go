package collector

// Scraper interface and stub for HTTP page fetching, HTML cleanup & rate limiting.
type Scraper interface {
	// TODO: Define methods.
}

type StubScraper struct{}

func NewScraper() Scraper {
	return &StubScraper{}
}
