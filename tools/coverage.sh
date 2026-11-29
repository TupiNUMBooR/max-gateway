#!/usr/bin/env bash
# coverage.sh
# Run from the max-gateway repository root.
set -euo pipefail

mkdir -p ./user

(
  cd src
  go test -coverpkg=./... -coverprofile=../user/coverage.out ./...
  go tool cover -func=../user/coverage.out
  go tool cover -html=../user/coverage.out -o ../user/coverage.html
)
