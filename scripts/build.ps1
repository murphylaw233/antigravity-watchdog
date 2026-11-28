param(
    [string]$OutDir = ""
)

$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = "amd64"
    if (-not $env:GOCACHE) {
        $env:GOCACHE = Join-Path $repoRoot ".gocache"
    }

    $goExe = "C:\Program Files\Go\bin\go.exe"
    if (-not (Test-Path $goExe)) {
        $goExe = "go"
    }

    & $goExe build -mod=readonly ./...
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }

    if ([string]::IsNullOrWhiteSpace($OutDir)) {
        $binDir = Join-Path $repoRoot "bin"
    }
    elseif ([System.IO.Path]::IsPathRooted($OutDir)) {
        $binDir = $OutDir
    }
    else {
        $binDir = Join-Path $repoRoot $OutDir
    }
    if (-not (Test-Path $binDir)) {
        New-Item -ItemType Directory -Path $binDir | Out-Null
    }

    & $goExe build -mod=readonly -o (Join-Path $binDir "ag-watchdog.exe") .\cmd\ag-watchdog
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }

    & $goExe build -mod=readonly -o (Join-Path $binDir "ag-hook.exe") .\cmd\ag-hook
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }
}
finally {
    Pop-Location
}
