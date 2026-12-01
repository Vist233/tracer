# Test infrastructure. Targets that belong to later steps fail loudly
# instead of pretending to pass.
GO ?= go

.PHONY: tools stores check release quick hooks test fmt-check vet unit race linux bench corpus fuzz full it e2e stress stress-money stress-cache stress-refusal formal docker-test docker-stress live live-load load deploy-test

## check: the short process, before every push (about 3 minutes): everything once, both kinds of race, short fuzz
check:
	scripts/test.sh check

## release: the long process, before publishing a version (1 to 2 hours); LIVE=1 adds the paid provider test
release:
	scripts/test.sh release

## quick: seconds; what the pre-commit hook runs
quick: fmt-check vet
	$(GO) test ./internal/archtest

## formal: check the TLA+ models in formal/ with TLC (needs Java)
formal:
	sh scripts/formal.sh

## hooks: run quick before commits and check before pushes
hooks:
	git config core.hooksPath scripts/hooks

## test: formatting, vet, and every unit/contract/component test with the race detector
test: fmt-check vet unit

fmt-check:
	@out="$$(gofmt -s -l .)"; if [ -n "$$out" ]; then echo "gofmt -s needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...
	cd tools/mockllm && $(GO) vet ./...
	cd tools/loadgen && $(GO) vet ./...

unit:
	$(GO) test -race -short ./...
	cd tools/mockllm && $(GO) test -race -short ./...
	cd tools/loadgen && $(GO) test -race -short ./...

## race: the concurrency-heavy packages again and again under the race detector, on 1, 4 and 8
## CPUs (different thread counts reshuffle scheduling and expose timing-dependent races)
RACECOUNT ?= 5
race:
	$(GO) test -race -count=$(RACECOUNT) -cpu 1,4,8 -timeout 30m ./internal/server ./internal/proxy ./internal/dispatch ./internal/capacity ./internal/telemetry ./internal/pipeline ./internal/reqctx ./internal/observe ./internal/budget ./internal/journal ./internal/auth ./internal/store ./internal/admin ./cmd/tracer

## linux: the deployment target builds and vets cleanly for Linux (amd64 and arm64)
linux:
	GOOS=linux GOARCH=amd64 $(GO) vet ./...
	GOOS=linux GOARCH=amd64 $(GO) build -o /dev/null ./cmd/tracer
	GOOS=linux GOARCH=arm64 $(GO) build -o /dev/null ./cmd/tracer

## bench: every microbenchmark, saved as bench/$(NAME).txt (default: latest) for later comparison
NAME ?= latest
bench:
	scripts/bench.sh $(NAME)

## corpus: every ShareGPT conversation through the parser (dataset kept outside the repository)
DATASETS ?= ../datasets
corpus:
	TRACER_DATASET_DIR=$(abspath $(DATASETS)) $(GO) test -run Corpus -v -count=1 -timeout 30m ./internal/protocol

## fuzz: every fuzz target for FUZZTIME each (default 30s)
FUZZTIME ?= 30s
fuzz:
	$(GO) test -run '^$$' -fuzz '^FuzzValid$$' -fuzztime $(FUZZTIME) ./internal/jsonscan
	$(GO) test -run '^$$' -fuzz '^FuzzKeys$$' -fuzztime $(FUZZTIME) ./internal/jsonscan
	$(GO) test -run '^$$' -fuzz '^FuzzUnescape$$' -fuzztime $(FUZZTIME) ./internal/jsonscan
	$(GO) test -run '^$$' -fuzz '^FuzzParseChat$$' -fuzztime $(FUZZTIME) ./internal/protocol
	$(GO) test -run '^$$' -fuzz '^FuzzClassifyChunk$$' -fuzztime $(FUZZTIME) ./internal/protocol
	$(GO) test -run '^$$' -fuzz '^FuzzEdit$$' -fuzztime $(FUZZTIME) ./internal/protocol
	$(GO) test -run '^$$' -fuzz '^FuzzClassify$$' -fuzztime $(FUZZTIME) ./internal/provider
	$(GO) test -run '^$$' -fuzz '^FuzzTranslate$$' -fuzztime $(FUZZTIME) ./internal/provider
	$(GO) test -run '^$$' -fuzz '^FuzzSSE$$' -fuzztime $(FUZZTIME) ./internal/protocol
	$(GO) test -run '^$$' -fuzz '^FuzzRead$$' -fuzztime $(FUZZTIME) ./internal/journal

## full: the release / end-of-module check: everything above, all modules together
full: test linux race fuzz corpus e2e
	scripts/bench.sh $(NAME)

## it: integration tests with PostgreSQL and Redis (requires make stores or TRACER_PG_URL/TRACER_REDIS_URL)
it:
	TRACER_PG_URL=$${TRACER_PG_URL:-postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable} \
	TRACER_REDIS_URL=$${TRACER_REDIS_URL:-redis://127.0.0.1:16379/0} \
	$(GO) test -race -count=1 -v ./internal/store ./internal/admin
	TRACER_PG_URL=$${TRACER_PG_URL:-postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable} \
	TRACER_REDIS_URL=$${TRACER_REDIS_URL:-redis://127.0.0.1:16379/0} \
	$(GO) test -race -count=1 -v -run 'WithTheDatabase|ShareRedis' ./cmd/tracer

## e2e: real gateway + mockllm binaries over TCP (ports 18100-18190)
e2e:
	scripts/e2e.sh

## stress: high concurrency, overload and chaos against the real binaries, first the plain build
## (numbers), then the race-detector build (correctness); ports 18200-18290, about 10 minutes
stress:
	scripts/stress.sh plain
	scripts/stress.sh race

## stress-money: money and limits under load (two gateways, PostgreSQL and Redis from make stores)
stress-money:
	scripts/stress.sh money
	scripts/stress.sh money-race

## stress-cache: prompt-cache affinity at load (400 conversations x 20 turns, 200 at a time, race detector)
stress-cache:
	TRACER_STRESS_CACHE=1 $(GO) test -race -count=1 -run 'TestAffinityUnderLoad' -v ./cmd/tracer

## stress-refusal: an empty provider account under load (10,000 requests, 50 at a time, race detector, OP-6)
stress-refusal:
	TRACER_STRESS_REFUSAL=1 $(GO) test -race -count=1 -run 'TestOP6EmptyAccountUnderLoad' -v -timeout 20m ./cmd/tracer

## tools: install staticcheck and govulncheck into bin/tools (versions pinned)
tools:
	GOBIN=$(abspath bin/tools) $(GO) install honnef.co/go/tools/cmd/staticcheck@2026.2.2
	GOBIN=$(abspath bin/tools) $(GO) install golang.org/x/vuln/cmd/govulncheck@v1.10.0

## stores: start the own containers for the store tests (127.0.0.1 only; data is thrown away)
stores:
	docker start tracer-postgres 2>/dev/null || docker run -d --name tracer-postgres -p 127.0.0.1:15432:5432 -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=tracer postgres:18
	docker start tracer-redis 2>/dev/null || docker run -d --name tracer-redis -p 127.0.0.1:16379:6379 redis:7.4

## deploy-test: the local deployment test (D-61): two gateway containers, PostgreSQL, Redis, mockllm (deploy/)
deploy-test:
	scripts/deploy-test.sh

## live: small paid calls to the configured provider (key from the environment)
live:
	$(GO) test -tags live -run 'TestLive$$' -v -count=1 -timeout 15m ./cmd/tracer

## live-load: up to 1,000 small paid requests per provider through the gateway (TRACER_LIVE_N, TRACER_LIVE_CONC,
## TRACER_LIVE_ONLY=commandcode,deepseek); checks exact token accounting and the gateway's own time
live-load:
	$(GO) test -tags live -run TestLiveLoad -v -count=1 -timeout 60m ./cmd/tracer

## docker-test / docker-stress: the same checks on Linux, in a 4 GB container (scripts/docker.sh)
docker-test:
	scripts/docker.sh test
docker-stress:
	scripts/docker.sh stress

## load: run an experiment spec, for example make load SPEC=e1 (result folder: bin/load/results/SPEC-TIME)
SPEC ?= e1
load:
	$(GO) build -o bin/load/gateway ./cmd/tracer
	cd tools/mockllm && $(GO) build -o ../../bin/load/mockllm ./cmd/mockllm
	cd tools/loadgen && $(GO) build -o ../../bin/load/experiment ./cmd/experiment
	bin/load/experiment -spec experiments/$(SPEC).json -data $(DATASETS) -out bin/load/results/$(SPEC)-$$(date +%Y%m%d-%H%M%S)
