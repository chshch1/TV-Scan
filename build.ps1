# 一键构建（Windows）：还原图标 → 生成 .syso 资源（exe 图标 + 高 DPI manifest）→ 编译 扫描工具.exe
$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot

New-Item -ItemType Directory -Force -Path icons | Out-Null
if (-not (Test-Path icons\app.ico)) {
    [IO.File]::WriteAllBytes("$PWD\icons\app.ico", [Convert]::FromBase64String((Get-Content icons\app.ico.b64 -Raw)))
    Write-Host "已还原 icons\app.ico"
}

$rsrc = Join-Path (go env GOPATH) "bin\rsrc.exe"
if (-not (Test-Path $rsrc)) {
    Write-Host "安装 rsrc..."
    go install github.com/akavel/rsrc@latest
}
& $rsrc -manifest app.manifest -ico icons\app.ico -o rsrc_windows_amd64.syso

go build -trimpath -ldflags="-H windowsgui -s -w" -o "扫描工具.exe" .
Get-Item "扫描工具.exe" | Select-Object Name, Length
