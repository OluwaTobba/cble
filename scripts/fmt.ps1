# Equivalent of: make fmt. Rewrites Go files in place.
$ErrorActionPreference = 'Stop'
gofmt -w .
exit $LASTEXITCODE
