# Equivalent of: make fmt-check. Never writes. Exits 1 and lists files that need formatting.
$ErrorActionPreference = 'Stop'
$unformatted = gofmt -l .
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
if ($unformatted) {
    Write-Output 'gofmt: these files need formatting:'
    Write-Output $unformatted
    exit 1
}
exit 0
