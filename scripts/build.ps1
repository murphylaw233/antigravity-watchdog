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

    & $goExe build -mod=mod ./...

    $binDir = Join-Path $repoRoot "bin"
    if (-not (Test-Path $binDir)) {
        New-Item -ItemType Directory -Path $binDir | Out-Null
    }

    if (Test-Path (Join-Path $repoRoot "cmd\ag-watchdog")) {
        & $goExe build -mod=mod -o (Join-Path $binDir "ag-watchdog.exe") .\cmd\ag-watchdog
    }
    if (Test-Path (Join-Path $repoRoot "cmd\ag-hook")) {
        & $goExe build -mod=mod -o (Join-Path $binDir "ag-hook.exe") .\cmd\ag-hook
    }
}
finally {
    Pop-Location
}
