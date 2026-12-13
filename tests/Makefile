# SPDX-License-Identifier: MPL-2.0
#
# Terraform HTTP backend harness. `make` (or `make test`) builds the binary and
# runs the full harness against a disposable server: the client lifecycle, the
# backend migration test, the lock/method/size matrix, and force-unlock.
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

export TF PORT WORK BIN

.PHONY: test build lock-matrix force-unlock clean

test: build
	./run.sh

build:
	cd .. && go build -o dist/united ./cmd/united

lock-matrix:
	./lock-matrix.sh

force-unlock:
	./force-unlock.sh

clean:
	rm -rf "$(WORK)"
