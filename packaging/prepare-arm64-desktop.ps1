$ErrorActionPreference = 'Stop'
# windows-11-arm can leave first-logon privacy setup blocking Explorer.
# https://github.com/actions/runner-images/issues/14069
$policy = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\OOBE'
New-Item -Path $policy -Force | Out-Null
New-ItemProperty -Path $policy -Name DisablePrivacyExperience -Value 1 -PropertyType DWord -Force | Out-Null
$session = [Diagnostics.Process]::GetCurrentProcess().SessionId
$setup = Get-Process WWAHost -ErrorAction SilentlyContinue | Where-Object SessionId -eq $session
Write-Host "Completing desktop setup in session $session ($(@($setup).Count) privacy setup processes)"
$setup | Stop-Process -Force
