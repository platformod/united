.PHONY: help run runtime setup-localstack down build test
.DEFAULT_GOAL := help
.SHELLFLAGS := -c
.SHELL := bash

run = ~/go/bin/air

help:
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

runtime: ## Run Docker dependencies (LocalStack)
	docker compose up --quiet-pull -d

setup-localstack: ## Create the LocalStack S3 bucket and KMS alias
	docker compose up --quiet-pull -d localstack
	sleep 2
	AWS_PROFILE=localstack aws s3 ls united-test >/dev/null 2>&1 || AWS_PROFILE=localstack aws s3 mb s3://united-test
	AWS_PROFILE=localstack aws kms list-aliases | jq '.Aliases[] | select(.AliasName=="alias/united-test")' | grep united-test || AWS_PROFILE=localstack aws kms create-alias --alias-name alias/united-test --target-key-id $$(AWS_PROFILE=localstack aws kms create-key | jq -r '.KeyMetadata.KeyId') | cat

down: ## Down compose
	docker compose down

build:
	mise run build

run: ## Run united in dev mode with generated secrets
	UNITED_MASTER_KEY="$$(openssl rand -base64 32)" \
	UNITED_PB_ENCRYPTION="$$(openssl rand -hex 16)" \
	$(run)

test: ## Run Go tests
	go test ./...
