param(
    [string]$Version = "v1.0.0"
)

$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    $distDir = Join-Path $repoRoot "dist"
    New-Item -ItemType Directory -Force -Path $distDir | Out-Null

    $pkgName = "antigravity-watchdog-$Version-windows-amd64"
    $stageDir = Join-Path $distDir $pkgName
    if (Test-Path $stageDir) {
        Remove-Item -Recurse -Force $stageDir
    }
    New-Item -ItemType Directory -Force -Path $stageDir | Out-Null

    & (Join-Path $PSScriptRoot "build.ps1") -OutDir $stageDir
    if ($LASTEXITCODE -ne 0) {
        throw "build.ps1 failed with exit code $LASTEXITCODE"
    }

    $items = @(
        (Join-Path $repoRoot "README.md"),
        (Join-Path $repoRoot "README.en.md"),
        (Join-Path $repoRoot "LICENSE")
    )
    foreach ($item in $items) {
        if (-not (Test-Path $item)) {
            throw "Missing release artifact: $item"
        }
        Copy-Item -Path $item -Destination $stageDir -Force
    }

    $zipPath = Join-Path $distDir "$pkgName.zip"
    if (Test-Path $zipPath) {
        Remove-Item -Force $zipPath
    }
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [System.IO.Compression.ZipFile]::CreateFromDirectory($stageDir, $zipPath, [System.IO.Compression.CompressionLevel]::Optimal, $false)

    $hash = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
    $sumsPath = Join-Path $distDir "SHA256SUMS.txt"
    "$hash  $pkgName.zip" | Set-Content -Path $sumsPath -Encoding ascii

    Remove-Item -Recurse -Force $stageDir
    Write-Output "Created $zipPath"
    Write-Output "SHA256: $hash"
}
finally {
    Pop-Location
}
