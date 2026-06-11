#!/bin/sh
# Cross-compile poclaw for the Pomera DM200 (Debian, ARMv7 / armhf).
# Produces a single static binary: ./poclaw
set -e
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
  go build -ldflags="-s -w" -o poclaw .
echo "built ./poclaw"
file poclaw 2>/dev/null || true
