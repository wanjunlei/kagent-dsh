.DEFAULT_GOAL := help
SHELL := /bin/bash
.PHONY: help deps go-deps build check test test-unit test-node test-native ci doctor image verify-candidate test-contract-image test-node-image vet

help:
	@printf '%s\n' \
	  'make deps            Install pinned runtime npm dependencies' \
	  'make go-deps         Download pinned Go dependencies' \
	  'make build           Build adapter in .build/ (no SSH or cluster)' \
	  'make check           Check JSON, Python, shell and JavaScript syntax' \
	  'make test            Go unit tests + Node protocol tests' \
	  'make test-native     Real DSH integration (Linux sandbox required)' \
	  'make vet             Static analysis of all project Go packages' \
	  'make ci              Static checks + unit/Node tests, no cluster' \
	  'make doctor          Show local tool/dependency readiness' \
	  'make image           Build Linux/amd64 runtime image (DSH_IMAGE=...)' \
	  'make test-node-image  Run Node suite in local candidate image' \
	  'make test-contract-image  Check official HITL in local candidate image' \
	  'make verify-candidate     Verify new local candidate independently'

deps:
	npm ci --ignore-scripts --no-audit --no-fund

go-deps:
	$${DSH_GO:-go} mod download

build:
	bash scripts/build.sh

check:
	python3 scripts/check.py

test: test-unit test-node

test-unit:
	bash scripts/test.sh unit

test-node:
	bash scripts/test.sh node

test-native:
	bash scripts/test.sh native

ci:
	bash scripts/ci.sh

doctor:
	python3 scripts/doctor.py

image:
	bash scripts/image.sh

test-contract-image:
	bash scripts/test-contract-image.sh

verify-candidate:
	python3 scripts/verify-candidate.py

test-node-image:
	bash scripts/test-node-image.sh

vet:
	CGO_ENABLED=0 $${DSH_GO:-go} vet -p $${DSH_GO_JOBS:-2} ./...
