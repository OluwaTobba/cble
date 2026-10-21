# Equivalent of: make sqlc-check. Regenerates into a copy and compares with the committed output.
$ErrorActionPreference = 'Stop'
$gen = 'internal\store\db'
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('sqlc-check-' + [guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
Copy-Item -Recurse $gen (Join-Path $tmp 'before')
sqlc generate
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
$before = Join-Path $tmp 'before'
$changed = $false
foreach ($f in Get-ChildItem -Recurse -File $before) {
    $rel = $f.FullName.Substring($before.Length)
    $new = Join-Path $gen $rel
    if (-not (Test-Path $new) -or (Get-FileHash $f.FullName).Hash -ne (Get-FileHash $new).Hash) { $changed = $true }
}
if ($changed) { Write-Output 'sqlc output changed'; exit 1 }
Write-Output 'sqlc output is reproducible'
exit 0
