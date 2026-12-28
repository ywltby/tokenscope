#Requires -Version 7
# MyGo v0.11.1 declares the directory page before its normal include.
# Limit the compiler adapter to this build, and resolve NSIS before adding it.
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$tools = Join-Path $root 'build/installer-tools'
$compiler = (Get-Command makensis.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
if (-not $compiler) {
    $compiler = @(
        "${env:ProgramFiles(x86)}\NSIS\makensis.exe"
        "$env:ProgramFiles\NSIS\makensis.exe"
        "$env:LOCALAPPDATA\mygo\nsis-3.13\Bin\makensis.exe"
        "$tools\nsis-3.13\Bin\makensis.exe"
    ) | Where-Object { Test-Path -LiteralPath $_ -PathType Leaf } | Select-Object -First 1
}
New-Item -ItemType Directory -Path "$tools\adapter" -Force | Out-Null
if (-not $compiler) {
    # Same zip and checksum as github.com/egoist/mygo v0.11.1 internal/nsis.
    $zip = Join-Path $tools 'nsis-3.13.zip'
    Invoke-WebRequest 'https://github.com/egoist/mygo/releases/download/nsis-3.13/nsis-3.13.zip' -OutFile $zip
    if ((Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash -ne 'ba63dffc4410ee89193e1cb5a41989991bd77c61068da17e3156d136b7b0b3d8') {
        throw 'NSIS package checksum mismatch'
    }
    Expand-Archive -LiteralPath $zip -DestinationPath $tools -Force
    $compiler = (Get-Item -LiteralPath "$tools\nsis-3.13\Bin\makensis.exe").FullName
}
$prior = $env:PATH, $env:TS_MAKENSIS, $env:TS_BUILD_ROOT
Push-Location $root
try {
    go build -o "$tools\adapter\makensis.exe" ./cmd/installer-nsis
    if ($LASTEXITCODE) { throw 'Cannot build installer adapter' }
    $env:TS_MAKENSIS = $compiler
    $env:TS_BUILD_ROOT = $root
    if ($compiler -eq "$tools\adapter\makensis.exe") { throw 'Recursive NSIS adapter' }
    $env:PATH = "$tools\adapter;$env:PATH"
    go tool mygo build -platform windows/amd64
    if ($LASTEXITCODE) { throw 'Cannot build TokenScope installer' }
} finally {
    $env:PATH, $env:TS_MAKENSIS, $env:TS_BUILD_ROOT = $prior
    Pop-Location
}
