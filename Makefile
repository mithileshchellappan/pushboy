.PHONY: check lint deadcode build test hooks

check: lint deadcode build test

lint:
	@files=$$(gofmt -l cmd internal scripts) && { test -z "$$files" || { echo "$$files"; exit 1; }; }
	go mod tidy -diff
	go vet ./...
	golangci-lint run
	shellcheck .githooks/pre-commit deploy/*.sh scripts/*.sh scripts/perf/*.sh
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.10
	git diff --check
	git diff --cached --check

build:
	go build -trimpath ./...

deadcode:
	@findings=$$(mktemp) && trap 'rm -f "$$findings"' EXIT && \
		GOTOOLCHAIN=go1.26.11 go run golang.org/x/tools/cmd/deadcode@v0.53.0 ./... > "$$findings" && \
		{ test ! -s "$$findings" || { cat "$$findings"; exit 1; }; }

test:
	bash scripts/test-sql-review.sh
	bash scripts/perf/compare_test.sh
	bash scripts/test-go.sh

hooks:
	git config --local core.hooksPath .githooks
