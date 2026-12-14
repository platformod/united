# SPDX-License-Identifier: MPL-2.0
#
# Terraform HTTP backend harness. `make` (or `make test`) builds the binary and
# runs the full harness against a disposable server: the client lifecycle, the
# backend migration test, the lock/method/size matrix, and force-unlock.
#
# `make external` runs the same harness against an already-running server. It
# sets EXTERNAL=1 for run.sh and does not build a binary. The caller supplies
# BASE_URL, MATRIX_GROUP_ID, TF_HTTP_USERNAME, and TF_HTTP_PASSWORD in the
# environment. MATRIX_SUPERUSER_EMAIL and MATRIX_SUPERUSER_PASSWORD keep the
# same-ID replay expiry assertion; without them, only that assertion is skipped
# with a log line.
#
# The individual targets check one contract against an already-running server;
# they read BASE_URL, MATRIX_GROUP_ID, TF_HTTP_USERNAME, TF_HTTP_PASSWORD, and
# WORK_DIR from the environment. `make test` is the supported entry point.
#
# Generated files land in .work/, which is git-ignored.

SHELL := /bin/bash

TF ?= terraform
PORT ?= 18090
WORK ?= .work
BIN ?= ../dist/united
EXTERNAL ?= 0

export TF PORT WORK BIN EXTERNAL

.PHONY: test build external lock-matrix force-unlock clean

test: build
	./run.sh

build:
	cd .. && go build -o dist/united ./cmd/united

# External-server mode: no build, no data directory, no server lifecycle.
external:
	EXTERNAL=1 ./run.sh

lock-matrix:
	./lock-matrix.sh

force-unlock:
	./force-unlock.sh

clean:
	rm -rf "$(WORK)"
