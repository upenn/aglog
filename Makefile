BINARY := aglog
PREFIX  ?= /usr/local/bin

build:
	go build -o $(BINARY) .

test: test-testenv
	go test ./... -v

test-testenv:
	sh tools/testenv-selftest

vet:
	go vet ./...

install: build
	install -m 0755 $(BINARY) $(PREFIX)/$(BINARY)

.PHONY: build test test-testenv vet install
