.PHONY: test vet build run doctor clean

CGO_ENABLED ?= 1

test:
	CGO_ENABLED=$(CGO_ENABLED) go test ./...

vet:
	CGO_ENABLED=$(CGO_ENABLED) go vet ./...

build:
	mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) go build -trimpath -ldflags='-s -w' -o bin/podploy ./cmd/podploy

run:
	CGO_ENABLED=$(CGO_ENABLED) go run ./cmd/podploy serve

doctor:
	go run ./cmd/podploy doctor

clean:
	rm -rf bin
