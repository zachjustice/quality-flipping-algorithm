#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=1 GOWORK=off
go version
"$CC" --version
cp spike/main.go.txt smoke.go
go build -o smoke smoke.go
cp main.go.txt main.go
rpath='$ORIGIN'
if [[ $(go env GOOS) == darwin ]]; then rpath=@loader_path; fi
go build -ldflags "-extldflags=-Wl,-rpath,$rpath" -o probe main.go
