#Requires -Version 5.1
<#
.SYNOPSIS
    Windows 环境一键初始化与依赖检查脚本 (PowerShell)
.DESCRIPTION
    检查 Go 1.27+（go.mod 要求）以及可选的 Zig (用于本地 WAA 签名服务构建)。
#>
[CmdletBinding()]
param()

$ErrorActionPreference = "Stop"

# 统一控制台编码为 UTF-8，彻底杜绝 CMD 与 Windows Terminal 乱码
try {
    [Console]::OutputEncoding = [System.Text.Encoding]::UTF8
    $OutputEncoding = [System.Text.Encoding]::UTF8
} catch {}

$ProjectRoot = Split-Path -Parent $PSScriptRoot

function Write-Step([string]$msg) {
    Write-Host "[setup-env] $msg" -ForegroundColor Cyan
}

function Write-Success([string]$msg) {
    Write-Host "[setup-env] $msg" -ForegroundColor Green
}

function Write-Warn([string]$msg) {
    Write-Host "[setup-env] $msg" -ForegroundColor Yellow
}

Write-Step "正在检查 Windows 开发环境..."

# 1. 检查 Go 1.27+
$goFound = $false
if (Get-Command "go" -ErrorAction SilentlyContinue) {
    Push-Location -LiteralPath $ProjectRoot
    try {
        $ver = (go version)
        $goExit = $LASTEXITCODE
    } finally {
        Pop-Location
    }
    if ($goExit -eq 0 -and $ver -match "^go version go(\d+)\.(\d+)") {
        $major = [int]$Matches[1]
        $minor = [int]$Matches[2]
        if ($major -gt 1 -or ($major -eq 1 -and $minor -ge 27)) {
            Write-Success "检测到 $ver"
            $goFound = $true
        } else {
            Write-Warn "检测到 Go $major.$minor，但 go.mod 要求 >= 1.27。请从 https://go.dev/dl/ 升级。"
        }
    }
}
if (-not $goFound) {
    Write-Warn "未检测到 Go 1.27+。推荐执行: winget install GoLang.Go （或从 https://go.dev/dl/ 下载安装）。"
    exit 1
}

# 2. 检查本地 WAA 签名服务产物
$signerExe = "$ProjectRoot\waa-signer\bin\waa-signer.exe"
Write-Host ""
if (Test-Path $signerExe) {
    Write-Success "检测到本地 WAA 签名服务二进制已就绪: $signerExe"
} else {
    Write-Host "==================================================================" -ForegroundColor Yellow
    Write-Host "【可选推荐】构建本地高性能 WAA 签名服务 (waa-signer):" -ForegroundColor Yellow
    Write-Host "  若需使用本地原生 SpiderMonkey 152 毫秒级签名并脱离外部依赖:" -ForegroundColor White
    Write-Host "    .\waa-signer\build.bat" -ForegroundColor Cyan
    Write-Host "  (推荐前置环境: winget install GoLang.Go zig.zig)" -ForegroundColor Gray
    Write-Host "  [提示] 若跳过编译，可在 config.yaml 或环境变量 AISTUDIO_WAA_SERVER / AISTUDIO_PROOF_SERVER_URL 中配置远程签名节点。" -ForegroundColor Gray
    Write-Host "==================================================================" -ForegroundColor Yellow
}
Write-Host ""
Write-Success "环境检查完毕！启动服务命令: go run ./cmd/aistudio-api   （或 make build 后运行 .\bin\aistudio-api.exe）"
