# stray's service and uninstall as a Windows user without administrator rights.
# CI's own user is an administrator, for whom everything works, so this makes
# another one. For CI's throwaway machines only.
$ErrorActionPreference = 'Stop'
if (-not $env:CI) { throw 'only meant for CI: it creates a user' }
$user = 'straytest'
$password = 'Aa1!' + [guid]::NewGuid().ToString('N').Substring(0, 10)
$work = 'C:\stray-ci'       # anyone may write here
$locked = "$env:ProgramFiles\stray-ci"   # only administrators may
New-Item -ItemType Directory -Force $work, "$work\home", $locked | Out-Null
go build -o "$work\stray.exe" ./cmd/stray
if ($LASTEXITCODE) { throw 'build failed' }
Copy-Item "$work\stray.exe" "$locked\stray.exe"
Copy-Item install.ps1 $work
$secure = ConvertTo-SecureString $password -AsPlainText -Force
New-LocalUser $user -Password $secure | Out-Null
Add-LocalGroupMember -SID S-1-5-32-545 -Member $user -ErrorAction SilentlyContinue
icacls $work /grant "${user}:(OI)(CI)M" | Out-Null
$credential = New-Object pscredential $user, $secure
Set-Content "$work\empty" ''

function As-User($command, $want, $says) {
  Write-Host "== $user> $command"
  # The new process would otherwise get this user's folders.
  @('@echo off', "set USERPROFILE=$work\home", "set APPDATA=$work\home", "set LOCALAPPDATA=$work\home",
    "set TEMP=$work\home", "set TMP=$work\home", 'set GIT_CONFIG_GLOBAL=%USERPROFILE%\gitconfig', $command, 'exit /b %errorlevel%') |
    Set-Content "$work\run.cmd" -Encoding ascii
  $p = Start-Process "$env:SystemRoot\System32\cmd.exe" "/d /c $work\run.cmd" -Credential $credential -WorkingDirectory $work `
    -Wait -PassThru -RedirectStandardInput "$work\empty" -RedirectStandardOutput "$work\out" -RedirectStandardError "$work\err"
  $out = (Get-Content "$work\out", "$work\err" -Raw) -join "`n"
  Write-Host $out
  if (($p.ExitCode -eq 0) -ne $want) { throw "exit code $($p.ExitCode)" }
  if ($says -and $out -notmatch $says) { throw "didn't say '$says'" }
}
function Task { [bool](Get-ScheduledTask -TaskName repo-tracker -ErrorAction SilentlyContinue) }
$old = 'schtasks /Create /F /TN repo-tracker /SC ONLOGON /RL LIMITED /TR notepad.exe'

As-User $old $false   # what stray used to run; the reason for all this
As-User "$work\stray.exe service install" $true 'Installed scheduled task'
if (-not (Task)) { throw 'no task' }
As-User "$work\stray.exe service install" $true 'Installed scheduled task'
As-User "$work\stray.exe service uninstall" $true 'Removed'
if (Task) { throw 'the task is still there' }

Write-Host '== with a task an administrator made'
cmd /c $old
if ($LASTEXITCODE) { throw 'no task' }
As-User "$work\stray.exe service uninstall" $false 'administrator'
As-User "$work\stray.exe uninstall -y" $false 'administrator'
As-User "$work\stray.exe service install" $false 'administrator'
if (-not (Task)) { throw 'the task is gone' }
if (-not (Test-Path "$work\stray.exe")) { throw 'uninstall went on without removing the task' }
& "$work\stray.exe" service uninstall
if ($LASTEXITCODE -or (Task)) { throw 'an administrator should be able to' }

Write-Host '== in a folder only administrators may change'
As-User "set STRAY_INSTALL_DIR=$locked& powershell -NoProfile -ExecutionPolicy Bypass -File $work\install.ps1" $false 'needs administrator rights'
As-User "`"$locked\stray.exe`" uninstall -y" $false 'needs administrator rights to delete'
if (-not (Test-Path "$locked\stray.exe")) { throw 'deleted?' }
& "$locked\stray.exe" remove-program   # what the prompt would run
if ($LASTEXITCODE -or (Test-Path $locked)) { throw 'remove-program left something' }

Remove-LocalUser $user
Write-Host 'all as expected'
