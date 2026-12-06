<#
.SYNOPSIS
    构建纯 Go 验收程序并登记产物路径、哈希、标签与检出提交。
.DESCRIPTION
    验收驱动在准备隔离根前复核记录。此记录是受控构建的一致性证明，
    不替代独立的签名或发布证明。-SkipBuild 不跳过受控构建命令。
#>
[CmdletBinding()]
param(
    [string]$Exe,
    [string]$OutDir = 'qa-artifacts/acceptance-build',
    [switch]$SkipBuild
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
$buildCommand = 'go build -tags mygo_nowebview,acceptance -o build/acceptance/tokenscope.exe ./cmd/tokenscope'
$controlledArtifact = Join-Path $repo 'build/acceptance/tokenscope.exe'
if ([string]::IsNullOrWhiteSpace($Exe)) { $Exe = $controlledArtifact }

$exeFull = [IO.Path]::GetFullPath($(if ([IO.Path]::IsPathRooted($Exe)) { $Exe } else { Join-Path $repo $Exe }))
$controlledFull = [IO.Path]::GetFullPath($controlledArtifact)
if ($exeFull -ne $controlledFull) {
    throw "-Exe 只接受受控构建的实际产物 $controlledFull（收到 $exeFull）"
}

$previousCGO = $env:CGO_ENABLED
$previousFlags = $env:GOFLAGS
Write-Host "[record-acceptance-build] $buildCommand"
Push-Location -LiteralPath $repo
try {
    $env:CGO_ENABLED = '0'
    $env:GOFLAGS = '-tags=mygo_nowebview'
    & go build -tags 'mygo_nowebview,acceptance' -o build/acceptance/tokenscope.exe ./cmd/tokenscope
    if ($LASTEXITCODE -ne 0) { throw "acceptance 构建失败（退出码 $LASTEXITCODE）" }
}
finally {
    $env:CGO_ENABLED = $previousCGO
    $env:GOFLAGS = $previousFlags
    Pop-Location
}
if (-not (Test-Path -LiteralPath $exeFull -PathType Leaf)) {
    throw "受控命令运行后仍未找到验收产物：$exeFull"
}

$commit = [string](& git -C $repo rev-parse HEAD)
if ($LASTEXITCODE -ne 0 -or $commit -notmatch '^[0-9a-f]{40}$') {
    throw "无法确定当前检出的源提交：'$commit'"
}
$status = @(& git -C $repo status --porcelain)
if ($LASTEXITCODE -ne 0) { throw "无法确定受控构建源树状态" }
$sha256 = (Get-FileHash -Algorithm SHA256 -LiteralPath $exeFull).Hash.ToLowerInvariant()
$isCi = $env:GITHUB_ACTIONS -eq 'true'
$record = [ordered]@{
    kind             = 'tokenscope-acceptance-build'
    artifact_path    = $exeFull
    artifact_sha256  = $sha256
    build_command    = $buildCommand
    tags             = @('mygo_nowebview', 'acceptance')
    cgo_enabled      = 0
    source_commit    = $commit
    tree_clean       = $status.Count -eq 0
    tree_dirty_count = $status.Count
    builder          = if ($isCi) { 'ci' } else { 'local' }
    built_at         = (Get-Date).ToString('o')
    recorder         = 'scripts/record-acceptance-build.ps1'
}
if ($isCi) {
    $record.ci = [ordered]@{
        run_id      = $env:GITHUB_RUN_ID
        repository  = $env:GITHUB_REPOSITORY
        run_attempt = $env:GITHUB_RUN_ATTEMPT
        run_number  = $env:GITHUB_RUN_NUMBER
    }
}

$outFull = [IO.Path]::GetFullPath($(if ([IO.Path]::IsPathRooted($OutDir)) { $OutDir } else { Join-Path $repo $OutDir }))
[IO.Directory]::CreateDirectory($outFull) | Out-Null
$recordPath = Join-Path $outFull 'build-record.json'
$text = ($record | ConvertTo-Json -Depth 4).Replace([string][char]13, '')
[IO.File]::WriteAllText($recordPath, $text, [Text.UTF8Encoding]::new($false))
Write-Host "[record-acceptance-build] 记录 = $recordPath"
Write-Host ("  产物   = {0}" -f $exeFull)
Write-Host ("  SHA256 = {0}" -f $sha256)
Write-Host ("  提交   = {0}" -f $commit)
