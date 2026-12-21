package storage

// Store interface and stub for persisting historical analyses and checking outcomes.
type Store interface {
	// TODO: Define methods.
}

type StubStore struct{}

func NewStore() Store {
	return &StubStore{}
}
