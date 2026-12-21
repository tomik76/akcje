.PHONY: build-linux test vet clean

build-linux:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/akcje-linux-amd64 ./cmd/akcje

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf dist
