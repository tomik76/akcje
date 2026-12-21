package collector

// WebSearcher interface and stub for web search & news discovery.
type WebSearcher interface {
	// TODO: Define methods.
}

type StubWebSearcher struct{}

func NewWebSearcher() WebSearcher {
	return &StubWebSearcher{}
}
