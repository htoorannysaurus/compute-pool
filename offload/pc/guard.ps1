# cpu-offload game guard for a Windows PC (deployed with `cpu-offload setup-pc`, with games.txt beside it)
# Scheduled task CpuOffloadGuard (S4U, no window) runs this in a loop.
# While a watched game runs, the Ubuntu WSL distro (where every offloaded job runs) is stopped.
#   -Check : print GAME or CLEAR and exit (the server helper calls this before each job)
#   -Once  : one pass of the loop (testing)
param([switch]$Check, [switch]$Once)
$names = @(Get-Content (Join-Path $PSScriptRoot 'games.txt') -ErrorAction SilentlyContinue | ForEach-Object { [IO.Path]::GetFileNameWithoutExtension($_.Trim()) } | Where-Object { $_ }) + 'cpu-offload-standin'   # stand-in: for tests
$log = Join-Path $PSScriptRoot 'guard.log'
$env:WSL_UTF8 = '1'
function GameOn { [bool](Get-Process -Name $names -ErrorAction SilentlyContinue) }
if ($Check) { if (GameOn) { 'GAME' } else { 'CLEAR' }; exit 0 }
while ($true) {
  if (GameOn) {
    $running = @(wsl.exe -l --running -q 2>$null) | ForEach-Object { ($_ -replace "`0", '').Trim() }
    if ($running -contains 'Ubuntu') {
      wsl.exe --terminate Ubuntu *> $null
      Add-Content $log "$(Get-Date -Format s) game running: stopped Ubuntu (offloaded jobs)"
    }
  }
  if ($Once) { break }
  Start-Sleep -Seconds 20
}
