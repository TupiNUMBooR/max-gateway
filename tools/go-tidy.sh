#!/usr/bin/env bash
# go-tidy.sh
set -euo pipefail

cd src
go mod tidy
