GOWORK := off
export GOWORK

.PHONY: all build test vet tidy clean

all: vet test build

build:
	mkdir -p bin
	go build -o bin/overseer-ax ./cmd/overseer-ax
	go build -o bin/overseer-wrap ./cmd/overseer-wrap

test:
	go test -race ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
