GO ?= go
BUILD_DIR ?= build
DIST_DIR ?= dist
VERSION ?= $(shell awk -F '"' '/const Version =/{print $$2; exit}' version.go)
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || printf '0')
GO_BINARY := $(BUILD_DIR)/nanocode
GO_TARGETS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64

.DEFAULT_GOAL := check

.PHONY: all check fmt fmt-check vet test race build eval parity dist release-check \
	clean-go-artifacts

all: check

# 默认质量门验证 Go 1.26 实现。
check: fmt-check vet test parity

fmt:
	@gofmt -w $$(find . -name '*.go' -type f -not -path './.git/*')

fmt-check:
	@test -z "$$(gofmt -l $$(find . -name '*.go' -type f -not -path './.git/*'))" || \
		(printf '%s\n' 'Go files need gofmt:'; gofmt -l $$(find . -name '*.go' -type f -not -path './.git/*'); exit 1)

vet:
	$(GO) vet ./...

test:
	$(GO) test -count=1 ./...

race:
	$(GO) test -race -count=1 ./...

$(GO_BINARY): $(wildcard *.go) go.mod
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $@ .

build: $(GO_BINARY)
	$(GO_BINARY) --version

eval:
	$(GO) run . evals

parity:
	@cd migration && shasum -a 256 -c captures.sha256

dist:
	@mkdir -p $(BUILD_DIR)/release $(DIST_DIR)
	@set -e; \
	for target in $(GO_TARGETS); do \
		os=$${target%/*}; arch=$${target#*/}; \
		name=nanocode_$(VERSION)_$${os}_$${arch}; \
		stage=$(BUILD_DIR)/release/$$name; \
		rm -rf $$stage; \
		mkdir -p $$stage; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -buildvcs=false -trimpath -ldflags='-s -w' -o $$stage/nanocode .; \
		cp LICENSE README.md CHANGELOG.md $$stage/; \
		$(GO) run ./scripts/releasepack -output $(DIST_DIR)/$$name.tar.gz -root $$name -stage $$stage -epoch $(SOURCE_DATE_EPOCH); \
	done
	@cd $(DIST_DIR) && shasum -a 256 nanocode_$(VERSION)_*.tar.gz > checksums.txt

release-check: parity dist
	@cd $(DIST_DIR) && shasum -a 256 -c checksums.txt
	@sh scripts/check_go_distribution.sh $(DIST_DIR)/nanocode_$(VERSION)_*.tar.gz

clean-go-artifacts:
	@printf '%s\n' 'Go build artifacts are ignored under build/ and dist/; remove them manually if desired.'
