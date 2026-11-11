# Equivalent of: make ci. Runs the same steps in the same order. Stops at the first failure.
# Database-backed tests skip here unless the TEST_* variables are set. scripts\test-db.ps1 runs them in Compose.
$ErrorActionPreference = 'Stop'
$steps = @(
    @{ Name = 'fmt-check';    Cmd = { & "$PSScriptRoot\fmt-check.ps1" } },
    @{ Name = 'vet';          Cmd = { go vet ./... } },
    @{ Name = 'lint';         Cmd = { & "$PSScriptRoot\lint.ps1" } },
    @{ Name = 'test-race';    Cmd = { go test -race -count=3 -p 1 ./... } },
    @{ Name = 'sqlc-check';   Cmd = { & "$PSScriptRoot\sqlc-check.ps1" } },
    @{ Name = 'openapi-lint'; Cmd = { & "$PSScriptRoot\openapi-lint.ps1" } }
)
foreach ($s in $steps) {
    Write-Output "== $($s.Name)"
    & $s.Cmd
    if ($LASTEXITCODE -ne 0) { Write-Output "FAILED: $($s.Name) exit=$LASTEXITCODE"; exit $LASTEXITCODE }
}
Write-Output 'ci passed'
exit 0
