# Updates Lore's DSH (C:\dev\DSH) to the DSH version given, and re-adds its
# plugins: dsh-crew-inject and dsh-crew-trusted-network from the copies in
# plugins\ (copy dsh-crew's built package.json, cordis.patch.yml and lib\ over
# them first), and dsh-web-lan-access from GitHub. It stops the "crew dsh
# host" task while it runs, which stops any turn running in DSH, and starts it
# again. Backups go to run\backup-<time>.
#   powershell -ExecutionPolicy Bypass -File C:\dev\DSH\update.ps1 0.2.3-alpha.3
param([Parameter(Mandatory)][string]$Version)
# npm writes warnings to stderr; they must not stop the update.
$ErrorActionPreference = 'Continue'
. (Join-Path $PSScriptRoot 'common.ps1')
Set-Location $Root
$bak = Join-Path $Run ("backup-" + (Get-Date -Format yyyyMMdd-HHmmss))
New-Item -ItemType Directory -Force $bak | Out-Null
Copy-Item package.json, package-lock.json $bak
Copy-Item home\profiles\web\package.json (Join-Path $bak 'web-package.json')
"backup in $bak"

Stop-ScheduledTask -TaskPath '\crew\' -TaskName 'crew dsh host'
Get-CimInstance Win32_Process -Filter "Name='node.exe'" | Where-Object { $_.CommandLine -like "*@deepseek-ai*dsh*--port $Port*" } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force }
Start-Sleep 2

$pkg = Get-Content package.json -Raw | ConvertFrom-Json
$pkg.dependencies.'@deepseek-ai/dsh' = $Version
($pkg | ConvertTo-Json -Depth 5) | Set-Content -Encoding ascii package.json
cmd.exe /d /c "npm install --no-fund --no-audit 2>&1" | Select-Object -Last 6
"dsh " + (Get-Content node_modules\@deepseek-ai\dsh\package.json -Raw | ConvertFrom-Json).version

# pnpm treats an unchanged-version file dependency as installed even when its
# files changed, so each plugin is removed and added again.
foreach ($p in 'dsh-crew-inject', 'dsh-crew-trusted-network', 'dsh-web-lan-access') {
  node $Dsh plugin --profile web remove $p 2>&1 | Out-Null
}
node $Dsh plugin --profile web add 'file:C:/dev/DSH/plugins/crew-inject' 2>&1 | Select-Object -Last 1
node $Dsh plugin --profile web add 'file:C:/dev/DSH/plugins/trusted-network' 2>&1 | Select-Object -Last 1
node $Dsh plugin --profile web add 'github:AcidGr/dsh-web-lan-access' 2>&1 | Select-Object -Last 1
node $Dsh --profile web --dump-config > $null
"profile check exit $LASTEXITCODE"

Start-ScheduledTask -TaskPath '\crew\' -TaskName 'crew dsh host'
