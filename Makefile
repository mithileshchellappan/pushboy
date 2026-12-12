.PHONY: check lint deadcode test hooks

check: lint deadcode test

lint:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }
	go mod tidy -diff
	go vet ./...
	golangci-lint run

deadcode:
	sh scripts/check-deadcode.sh

test:
	bash scripts/perf/compare_test.sh
	bash scripts/test-go.sh

hooks:
	git config --local core.hooksPath .githooks
