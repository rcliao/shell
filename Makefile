.PHONY: build run test vet clean watch skills install-skills bench bench-pika bench-umb bench-cv bench-all verify-no-pii

BINARY := shell
PKG := ./cmd/shell
SKILLS_DIR := $(HOME)/.shell/skills

# Ghost's cross-encoder reranker has two compiled backends: a plain build
# gets single-threaded pure-Go inference (~3s per memory inject, measured
# 2026-07-23), the ORT build gets multi-threaded ONNX Runtime (~200ms).
# Auto-detect the ORT libs so a routine rebuild never silently reverts the
# daemons to the slow backend (that happened 21 minutes after the first ORT
# deploy). Libs: brew install onnxruntime; make -C ../ghost ort-install.
ORT_TOKENIZERS := $(HOME)/.ghost/libs/libtokenizers.a
ORT_DYLIB := /opt/homebrew/lib/libonnxruntime.dylib

build:
ifneq (,$(and $(wildcard $(ORT_TOKENIZERS)),$(wildcard $(ORT_DYLIB))))
	CGO_LDFLAGS="-L$(HOME)/.ghost/libs -L/opt/homebrew/lib" CGO_ENABLED=1 \
	  go build -tags=ORT -o $(BINARY) $(PKG)
	@echo "==> built with ORT reranker backend"
else
	go build -o $(BINARY) $(PKG)
	@echo "==> built with pure-Go reranker backend (ORT libs not found)"
endif

run: build
	./$(BINARY) daemon

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -f $(BINARY) shell-bench

# Cycle 144: pre-commit guard — fails if any STAGED file contains real-user
# tokens (family names, persona nicknames, specific health details). Run
# before `git commit` to avoid leaking production conversation data into
# the public repo.
#
# Run on staged files only (so untracked private artifacts like .evolve/cycles/
# don't trip it). To check the full working tree, pass FILES=$$(git ls-files).
verify-no-pii:
	@FILES="$${FILES:-$$(git diff --cached --name-only --diff-filter=ACM)}"; \
	if [ -z "$$FILES" ]; then \
	  FILES="$$(git diff --name-only --diff-filter=ACM)"; \
	  if [ -z "$$FILES" ]; then echo "verify-no-pii: nothing staged or modified to check"; exit 0; fi; \
	  echo "verify-no-pii: nothing staged — checking modified working-tree files instead (stage first for the real gate)"; \
	fi; \
	PAT="$$(grep -vE '^(#|$$)' .github/pii-patterns.txt | paste -sd'|' -)"; \
	if [ -z "$$PAT" ]; then echo "FAIL — no patterns in .github/pii-patterns.txt"; exit 1; fi; \
	if [ -f "$$HOME/.shell/pii-patterns.txt" ]; then PAT="$$PAT|$$(paste -sd'|' "$$HOME/.shell/pii-patterns.txt")"; fi; \
	HITS=$$(echo "$$FILES" | grep -v '^.github/pii-patterns.txt$$' | xargs grep -lE "$$PAT" 2>/dev/null || true); \
	if [ -n "$$HITS" ]; then \
	  echo "FAIL — staged files contain restricted tokens:"; \
	  echo "$$HITS" | sed 's/^/  /'; \
	  echo ""; \
	  echo "Either move these to gitignored paths (.evolve/cycles/) or sanitize before committing."; \
	  exit 1; \
	fi; \
	echo "verify-no-pii: OK ($$(echo "$$FILES" | wc -l | tr -d ' ') staged file(s) clean)"

# LLM-free agent OS benchmarks. Writes JSON reports under .evolve/cycles/.
BENCH_SINCE ?= 7d
BENCH_DATE  := $(shell date +%Y-%m-%d)

bench: bench-pika bench-umb bench-cv

# Combined 6-dim dashboard (cycle 59): single-command regression detection.
bench-all:
	go build -o shell-bench ./cmd/shell-bench
	./shell-bench all-dims \
	  --out .evolve/cycles/$(BENCH_DATE)-bench-all-dims.json

bench-cv:
	go build -o shell-bench ./cmd/shell-bench
	./shell-bench cv \
	  --out .evolve/cycles/$(BENCH_DATE)-bench-cv.json

bench-pika:
	go build -o shell-bench ./cmd/shell-bench
	./shell-bench all --agent pikamini    --since $(BENCH_SINCE) \
	  --out .evolve/cycles/$(BENCH_DATE)-bench-pikamini.json

bench-umb:
	go build -o shell-bench ./cmd/shell-bench
	./shell-bench all --agent umbreonmini --since $(BENCH_SINCE) \
	  --out .evolve/cycles/$(BENCH_DATE)-bench-umbreonmini.json

watch: build
	./$(BINARY) daemon --watch

init: build
	./$(BINARY) init

# Build skill binaries
skills:
	go build -o skills/web-search/scripts/web-search ./cmd/shell-search
	go build -o skills/generate-image/scripts/generate-image ./cmd/shell-imagen
	@# The real CLI lives in the shell-browser module (flags, refs, --session);
	@# the old in-repo wrapper ignored every flag the SKILL.md documents.
	go build -o skills/browser/scripts/browser github.com/rcliao/shell-browser/cmd/shell-browser

# Install skills to ~/.shell/skills/
install-skills: skills
	@for skill in web-search generate-image browser hello weather summarize shell-pm shell-tunnel shell-relay shell-schedule shell-remember shell-task project; do \
		mkdir -p $(SKILLS_DIR)/$$skill/scripts; \
		cp skills/$$skill/SKILL.md $(SKILLS_DIR)/$$skill/; \
		if [ -d skills/$$skill/scripts ]; then \
			cp skills/$$skill/scripts/* $(SKILLS_DIR)/$$skill/scripts/; \
		fi; \
	done
	@echo "Skills installed to $(SKILLS_DIR)"
