package collector

// MarketClient interface and stub for macro & market environment data.
type MarketClient interface {
	// TODO: Define methods.
}

type StubMarketClient struct{}

func NewMarketClient() MarketClient {
	return &StubMarketClient{}
}
