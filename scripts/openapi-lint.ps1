# Equivalent of: make openapi-lint. Lints api/openapi.yaml with a pinned Redocly CLI (config: redocly.yaml).
# Needs Node.js. The version is pinned here and in .github/workflows/ci.yml; keep them equal.
$ErrorActionPreference = 'Stop'
npx --yes @redocly/cli@2.71.1 lint api/openapi.yaml
exit $LASTEXITCODE
