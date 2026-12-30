.PHONY: check check-ios lint deadcode build test hooks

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

check-ios:
	cd sdk/ios && swift test -Xswiftc -warnings-as-errors
	cd sdk/ios && swift build -Xswiftc -warnings-as-errors --triple arm64-apple-ios15.0 --sdk "$$(xcrun --sdk iphoneos --show-sdk-path)"
	cd sdk/ios && xcodebuild docbuild -quiet -scheme Pushboy -destination generic/platform=iOS CODE_SIGNING_ALLOWED=NO OTHER_DOCC_FLAGS=--warnings-as-errors

hooks:
	git config --local core.hooksPath .githooks
