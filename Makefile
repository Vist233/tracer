# Test infrastructure (blueprint.md §3.3). Targets that belong to later steps fail loudly
# instead of pretending to pass.
GO ?= go

.PHONY: test fmt-check vet unit race bench corpus fuzz full it e2e load

## test: formatting, vet, and every unit/contract/component test with the race detector
test: fmt-check vet unit

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...
	cd tools/mockllm && $(GO) vet ./...

unit:
	$(GO) test -race -short ./...
	cd tools/mockllm && $(GO) test -race ./...

## race: the concurrency-heavy packages again and again under the race detector, on 1, 4 and 8
## CPUs (different thread counts reshuffle scheduling and expose timing-dependent races)
RACECOUNT ?= 5
race:
	$(GO) test -race -count=$(RACECOUNT) -cpu 1,4,8 -timeout 30m ./internal/server ./internal/proxy ./internal/telemetry ./internal/pipeline ./internal/reqctx ./cmd/gateway

## bench: every microbenchmark, saved as bench/$(NAME).txt (default: latest) for later comparison
NAME ?= latest
bench:
	scripts/bench.sh $(NAME)

## corpus: every ShareGPT conversation through the parser (dataset kept outside the repository)
DATASETS ?= ../datasets
corpus:
	LLMGW_DATASET_DIR=$(abspath $(DATASETS)) $(GO) test -run Corpus -v -count=1 -timeout 30m ./internal/protocol

## fuzz: every fuzz target for FUZZTIME each (default 30s)
FUZZTIME ?= 30s
fuzz:
	$(GO) test -run '^$$' -fuzz '^FuzzValid$$' -fuzztime $(FUZZTIME) ./internal/jsonscan
	$(GO) test -run '^$$' -fuzz '^FuzzKeys$$' -fuzztime $(FUZZTIME) ./internal/jsonscan
	$(GO) test -run '^$$' -fuzz '^FuzzParseChat$$' -fuzztime $(FUZZTIME) ./internal/protocol
	$(GO) test -run '^$$' -fuzz '^FuzzSSE$$' -fuzztime $(FUZZTIME) ./internal/protocol

## full: the release / end-of-module check: everything above, all modules together
full: test race fuzz corpus e2e
	scripts/bench.sh $(NAME)

it:
	@echo "make it: integration tests with PostgreSQL and Redis arrive in step 4.1"; exit 1

## e2e: real gateway + mockllm binaries over TCP (ports 18100-18190)
e2e:
	scripts/e2e.sh

load:
	@echo "make load: the load generator arrives in step 2"; exit 1
