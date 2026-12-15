#!/bin/sh
set -eu
mkdir -p dist/assets
go run ./cmd/afweb > dist/index.html
cp internal/studio/assets/* dist/assets/
cp dist/assets/favicon.ico dist/favicon.ico
install -m 644 "$(go env GOROOT)/lib/wasm/wasm_exec.js" dist/
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o dist/af.wasm ./cmd/afwasm
printf '%s\n' 'User-agent: *' 'Allow: /' 'Sitemap: https://agentflow.systems/sitemap.xml' > dist/robots.txt
echo '<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>https://agentflow.systems/</loc></url></urlset>' > dist/sitemap.xml
