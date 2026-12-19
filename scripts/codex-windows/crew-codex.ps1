# crew-codex in hooks mode: the crew messaging driver for Codex Desktop on
# Windows (one address per thread), whose mail each thread's own Codex hooks
# hand in (docs/codex-desktop.md). It reaches den-agents through the crew
# tunnel (~\.config\crew\env names its local ends).
$dir = Join-Path $env:USERPROFILE '.crew-services'
$log = Join-Path $dir 'logs\crew-codex.log'
$env:CREW_CODEX_ADAPTER = 'crew-codex-den-lore'
while ($true) {
    if ((Test-Path $log) -and (Get-Item $log).Length -gt 10MB) { Move-Item -Force $log "$log.1" }
    # cmd does the redirection, so the driver's log lines are written as they are.
    $exe = Join-Path $env:USERPROFILE '.local\bin\crew-codex.exe'
    cmd.exe /d /c "`"$exe`" serve-spool 2>> `"$log`""
    Add-Content $log ("{0} crew-codex exited with {1}" -f (Get-Date -Format o), $LASTEXITCODE)
    Start-Sleep -Seconds 5
}
