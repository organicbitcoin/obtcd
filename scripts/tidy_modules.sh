#!/usr/bin/env bash
set -euo pipefail

exec bash "$(dirname "$0")/for_each_go_module.sh" go mod tidy
