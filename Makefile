BINARY := munchbot
CMD    := ./cmd/munchbot

# go.mod's toolchain line is the one owner of the Go release; every recipe runs under it.
# `override` keeps a command-line (make GOTOOLCHAIN=local) or `make -e` environment
# value from replacing it or slipping past the guard below.
override export GOTOOLCHAIN := $(shell awk '/^toolchain /{print $$2}' go.mod)
ifeq ($(strip $(GOTOOLCHAIN)),)
$(error go.mod has no toolchain line; add "toolchain goX.Y.Z")
endif

.PHONY: dev build run test fmt vet tidy clean

## dev: run the app with hot reloading via air, locked in go.mod (the app loads .env itself)
dev:
	go tool air -c .air.toml

## build: compile the binary to bin/munchbot
build:
	go build -o bin/$(BINARY) $(CMD)

## run: build and run the binary (the app loads .env itself)
run: build
	./bin/$(BINARY)

## test: run the test suite
test:
	go test ./...

## fmt: format all Go source files
fmt:
	go fmt ./...

## vet: run go vet
vet:
	go vet ./...

## tidy: tidy go.mod/go.sum
tidy:
	go mod tidy

## clean: remove build artifacts
clean:
	rm -rf bin tmp
