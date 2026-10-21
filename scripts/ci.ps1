# Equivalent of: make ci. Runs the same steps in the same order. Stops at the first failure.
$ErrorActionPreference = 'Stop'
$steps = @(
    @{ Name = 'fmt-check';  Cmd = { & "$PSScriptRoot\fmt-check.ps1" } },
    @{ Name = 'vet';        Cmd = { go vet ./... } },
    @{ Name = 'lint';       Cmd = { staticcheck ./...; if ($LASTEXITCODE -eq 0) { govulncheck ./... } } },
    @{ Name = 'test-race';  Cmd = { go test -race -count=3 ./... } },
    @{ Name = 'sqlc-check'; Cmd = { & "$PSScriptRoot\sqlc-check.ps1" } }
)
foreach ($s in $steps) {
    Write-Output "== $($s.Name)"
    & $s.Cmd
    if ($LASTEXITCODE -ne 0) { Write-Output "FAILED: $($s.Name) exit=$LASTEXITCODE"; exit $LASTEXITCODE }
}
Write-Output 'ci passed'
exit 0
