GO ?= go
export GOTOOLCHAIN ?= go1.27.5
BIN := bin/gossip
PKGS := ./...
FUZZTIME ?= 10s
# The build version (logs, gossip_build_info, OTel service.version, /v1/health): the release
# tag vX.Y.Z on a released commit, vX.Y.Z-N-g<sha> after it, -dirty with local changes.
VERSION ?= $(shell git describe --tags --match 'v[0-9]*' --always --dirty 2>/dev/null || echo dev)
# Pinned tool versions, run with `go run` so nothing has to be installed first. CI uses the
# same versions (.github/workflows/ci.yml).
GOLANGCI_LINT ?= $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
GOVULNCHECK ?= $(GO) run golang.org/x/vuln/cmd/govulncheck@v1.10.0

.PHONY: all build generate test race e2e smoke scenario chaos soak otel-bench load lint vet fmt vuln fuzz-smoke mutation contract-tools grafana-check deploy-check check docker clean print-version testportal testportal-dev testportal-e2e sdk-check

all: check build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/gossip
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/gossip-smoke ./cmd/gossip-smoke

# Test portal (ADR 0031, docs/test-portal.md): the browser test consumer and the simulated
# trunk as a process. Not part of build or check: neither ships in the edge image.
testportal:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/gossip-testportal ./cmd/gossip-testportal
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w" -o bin/gossip-simtrunk ./test/simtrunk/cmd/gossip-simtrunk

# Local stack on loopback: simulated trunk, edge and portal, random secrets in a temporary
# directory; prints the portal URL, user and password. Ctrl-C stops all three.
testportal-dev: build testportal
	./scripts/testportal-dev.sh

# Portal end-to-end tests (test/testportal, build tag testportal): the Go e2e, then the
# browser suite (skipped without node and playwright unless GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1).
testportal-e2e:
	$(GO) test -tags testportal -count=1 -v ./test/testportal/...

# Node.js SDK (sdk/node, ADR 0045): what the CI jobs sdk-node and sdk-node-e2e run. Needs Node 20
# or newer. Not part of check: the edge does not depend on it. After a change in api/ run
# `npm run generate` in sdk/node.
sdk-check:
	cd sdk/node && npm ci --no-audit --no-fund && npm run generate:check && npm run lint && npm test \
		&& npm run test:pack && npm run test:e2e

# Bundles api/openapi.yaml and regenerates internal/control/api (oapi-codegen, pinned in go.mod).
generate:
	$(GO) generate $(PKGS)

test:
	$(GO) test $(PKGS)

race:
	$(GO) test -race -count=1 $(PKGS)

e2e:
	$(GO) test -race -count=1 -v ./test/e2e/...

# Binary smoke tests: builds cmd/gossip and cmd/gossip-smoke, runs them as processes against
# the simulated trunk and fake consumer (test/smoke, build tag smoke). About 20 s on a warm
# build cache, a few minutes cold; not part of check, run by its own CI job.
smoke:
	$(GO) test -tags smoke -count=1 -v ./test/smoke/

# Scenario stories (test/e2e/scenario_*_test.go, build tag scenario): long, multi-call
# end-to-end runs of how Agency and voice-core use the edge. Not part of check; a few minutes.
SCENARIO ?= .
scenario:
	$(GO) test -tags scenario -race -count=1 -p 1 -timeout 30m -v -run 'TestScenario$(SCENARIO)' ./test/e2e/

# Chaos and fault-injection suite (test/e2e/chaos_*_test.go, tag chaos; netem in test/netem):
# lossy SIP, impaired RTP, floods, consumer and storage outages, SIGKILL and restart, resource
# pressure. About 2 minutes with -race. GOSSIP_CHAOS_SEED replays a run, GOSSIP_CHAOS_OUTAGE
# lengthens the consumer and storage outages (default 15s). Not part of check.
chaos:
	$(GO) test -tags chaos -race -count=1 -p 1 -parallel 4 -timeout 30m -v -run 'TestChaos' ./test/e2e/

# Soak: steady mixed traffic against an edge process, sampling goroutines, heap, fds and the
# RTP pool. GOSSIP_SOAK_DURATION (default 2m; nightly 10m), GOSSIP_SOAK_CPS (default 10).
SOAK_DURATION ?= 2m
soak:
	GOSSIP_SOAK_DURATION='$(SOAK_DURATION)' $(GO) test -tags soak -count=1 -timeout 2h -v -run 'TestSoak' ./test/e2e/

# OTLP overhead benchmark (test/e2e/otel_bench_test.go, tag otelbench; ADR 0032 §8): an edge
# process under 200 live outbound calls with media, telemetry off, on to an in-process OTLP
# receiver, and on to a black-holing or refusing collector; CPU per call-second, allocations
# and heap after GC. About 10 minutes; run on an otherwise idle machine. GOSSIP_OTELBENCH_CALLS,
# _DURATION (window, default 60s), _ROUNDS, _MODES and _OUT (a Markdown table) tune it.
otel-bench:
	$(GO) test -tags otelbench -count=1 -timeout 1h -v -run 'TestOTelBench' ./test/e2e/

# Load smoke against SIPp (needs sipp on PATH: apt-get install sip-tester). Not part of check.
load:
	$(GO) test -tags load -race=false -count=1 -v ./test/load/

lint:
	$(GOLANGCI_LINT) run $(PKGS)

vet:
	$(GO) vet $(PKGS)

fmt:
	gofmt -s -w .

vuln:
	$(GOVULNCHECK) $(PKGS)

# Runs every Fuzz* target for $(FUZZTIME) each.
fuzz-smoke:
	./scripts/fuzz-smoke.sh $(FUZZTIME)

# Disables each security guard (// guard:M<n>) in a temporary copy of the tree and requires
# the tests named in scripts/mutation-guards.txt to fail (ADR 0007). Slow; not part of check.
mutation:
	./scripts/mutation-guards.sh

# Grafana Cloud as code (grafana/README.md): terraform fmt and validate (no backend, no
# credentials; needs terraform 1.10+ on PATH) and the rules and dashboard tests. Never applies.
grafana-check:
	terraform fmt -check -recursive grafana/terraform
	terraform -chdir=grafana/terraform init -backend=false -input=false
	terraform -chdir=grafana/terraform validate
	$(GO) test -count=1 ./grafana

# The EC2 deployment (deploy/terraform/README.md): fmt, validate, the modules' tests on mocked
# providers and the host's deploy script on fake commands. No credentials; never applies.
deploy-check:
	terraform fmt -check -recursive deploy/terraform
	terraform -chdir=deploy/terraform init -backend=false -input=false
	terraform -chdir=deploy/terraform validate
	terraform -chdir=deploy/terraform test
	terraform -chdir=deploy/terraform/gcp-vpn init -backend=false -input=false
	terraform -chdir=deploy/terraform/gcp-vpn validate
	terraform -chdir=deploy/terraform/gcp-vpn test
	./deploy/terraform/tests/deploy-script-test.sh

check: vet lint race fuzz-smoke vuln

# The api/tools generators must reproduce the committed fixtures exactly.
contract-tools:
	./scripts/check-contract-tools.sh

docker:
	docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) -t gossip:dev .

clean:
	rm -rf bin

# The version `make build` stamps; CI passes it to docker build (`make -s print-version`).
print-version:
	@echo $(VERSION)
