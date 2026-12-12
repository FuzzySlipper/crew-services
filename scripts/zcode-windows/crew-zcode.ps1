# crew-zcode: the crew messaging driver for ZCode (one address per session).
# It reaches den-agents through the crew tunnel (~\.config\crew\env names its
# local ends).
$dir = Join-Path $env:USERPROFILE '.crew-services'
$log = Join-Path $dir 'logs\crew-zcode.log'
while ($true) {
    if ((Test-Path $log) -and (Get-Item $log).Length -gt 10MB) { Move-Item -Force $log "$log.1" }
    # cmd does the redirection, so the driver's log lines are written as they are.
    $exe = Join-Path $env:USERPROFILE '.local\bin\crew-zcode.exe'
    cmd.exe /d /c "`"$exe`" serve 2>> `"$log`""
    Add-Content $log ("{0} crew-zcode exited with {1}" -f (Get-Date -Format o), $LASTEXITCODE)
    Start-Sleep -Seconds 5
}
