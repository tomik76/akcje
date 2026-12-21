package analyzer

// LLMClient provider-agnostic LLM client interface & stub.
type LLMClient interface {
	// TODO: Define methods.
}

type StubLLMClient struct{}

func NewLLMClient() LLMClient {
	return &StubLLMClient{}
}
