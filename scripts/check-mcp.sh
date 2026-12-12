#!/usr/bin/env bash
# Run from the module root. Only the disposable consumer needs the MCP SDK.
set -euo pipefail
root=$(pwd)
export GOTOOLCHAIN=$(go env GOVERSION)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp examples/tasks/tasks_af.go "$tmp/"
go run ./cmd/af gen mcp FastCode --dir "$tmp"
go run ./cmd/af gen mcp FastCode --dir "$tmp" --check
cp cmd/af/gen/testdata/mcp_test.go "$tmp/"
cd "$tmp"
go mod init example.org/consumer
go mod edit -replace "github.com/omniaura/agentflow=$root"
go get github.com/omniaura/agentflow/runtime/afagent@v0.0.0 github.com/mark3labs/mcp-go/server@v0.49.0 github.com/mark3labs/mcp-go/client@v0.49.0
go test -race ./...
