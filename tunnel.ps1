# Keeps a SOCKS5 tunnel to your SSH server on 127.0.0.1:1080 and reconnects if it drops.
# Setup: put the server (user@host) in tunnel.server next to this script (git ignores it),
#        or pass -Server user@host.
# Usage: .\tunnel.ps1            (leave the window open, Ctrl+C to stop)
# Then:  .\jsonscrape.exe -proxy socks5h://127.0.0.1:1080 -url "<page URL>" ...
param(
    [string]$Server,
    [int]$Port = 1080
)

$serverFile = Join-Path $PSScriptRoot "tunnel.server"
if (-not $Server -and (Test-Path $serverFile)) {
    $Server = "$(Get-Content $serverFile -TotalCount 1)".Trim()
}
if (-not $Server) {
    Write-Host "No server set: put user@host in $serverFile or pass -Server user@host"
    exit 1
}

while ($true) {
    Write-Host "$(Get-Date -Format T) connecting tunnel to $Server on 127.0.0.1:$Port"
    ssh -N -D "127.0.0.1:$Port" `
        -o ExitOnForwardFailure=yes `
        -o ServerAliveInterval=15 -o ServerAliveCountMax=3 `
        -o BatchMode=yes $Server
    Write-Host "$(Get-Date -Format T) tunnel closed (exit $LASTEXITCODE), reconnecting in 3s"
    Start-Sleep 3
}
