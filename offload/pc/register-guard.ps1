# Registers scheduled task CpuOffloadGuard on this PC (run by `cpu-offload setup-pc`).
# S4U logon: runs with no window, so it never pops up over a game.
$a = New-ScheduledTaskAction -Execute "powershell.exe" -Argument "-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File $env:USERPROFILE\cpu-offload\guard.ps1"
$t1 = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$t2 = New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) -RepetitionInterval (New-TimeSpan -Minutes 5)
$s = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable
$p = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType S4U -RunLevel Limited
Register-ScheduledTask -TaskName CpuOffloadGuard -Action $a -Trigger $t1,$t2 -Settings $s -Principal $p -Description "cpu-offload: stop the Ubuntu WSL distro while a game runs." -Force | Out-Null
Copy-Item C:\Windows\System32\PING.EXE $env:USERPROFILE\cpu-offload\cpu-offload-standin.exe -Force
Stop-ScheduledTask CpuOffloadGuard -ErrorAction SilentlyContinue   # restart so an edited guard.ps1 takes effect
Start-ScheduledTask CpuOffloadGuard
"CpuOffloadGuard: " + (Get-ScheduledTask CpuOffloadGuard).State
