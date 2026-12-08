GO ?= go
export GOTOOLCHAIN ?= go1.27.4
BIN := bin/gossip
PKGS := ./...
FUZZTIME ?= 10s
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: all build generate test race e2e load lint vet fmt vuln fuzz-smoke check docker clean

all: check build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/gossip

# Bundles api/openapi.yaml and regenerates internal/control/api (oapi-codegen, pinned in go.mod).
generate:
	$(GO) generate $(PKGS)

test:
	$(GO) test $(PKGS)

race:
	$(GO) test -race -count=1 $(PKGS)

e2e:
	$(GO) test -race -count=1 -v ./test/e2e/...

# Load smoke against SIPp (needs sipp on PATH: apt-get install sip-tester). Not part of check.
load:
	$(GO) test -tags load -race=false -count=1 -v ./test/load/

lint:
	golangci-lint run $(PKGS)

vet:
	$(GO) vet $(PKGS)

fmt:
	gofmt -s -w .

vuln:
	govulncheck $(PKGS)

# Runs every Fuzz* target for $(FUZZTIME) each.
fuzz-smoke:
	./scripts/fuzz-smoke.sh $(FUZZTIME)

check: vet lint race fuzz-smoke vuln

docker:
	docker build -f deploy/Dockerfile -t gossip:dev .

clean:
	rm -rf bin
