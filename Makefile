# Test infrastructure (blueprint.md §3.3). Targets that belong to later steps fail loudly
# instead of pretending to pass.
GO ?= go

.PHONY: test fmt-check vet unit bench it e2e load

## test: formatting, vet, and every unit/contract/component test with the race detector
test: fmt-check vet unit

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...
	cd tools/mockllm && $(GO) vet ./...

unit:
	$(GO) test -race ./...
	cd tools/mockllm && $(GO) test -race ./...

## bench: microbenchmarks, 10 runs each, for benchstat comparison between commits
bench:
	$(GO) test -run '^$$' -bench . -benchmem -count 10 ./... | tee bench.out

it:
	@echo "make it: integration tests with PostgreSQL and Redis arrive in step 4.1"; exit 1

e2e:
	@echo "make e2e: gateway + mockllm scenarios arrive in step 1.6"; exit 1

load:
	@echo "make load: the load generator arrives in step 2"; exit 1
