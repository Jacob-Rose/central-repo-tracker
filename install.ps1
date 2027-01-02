# Install the latest Stray agent for this user on Windows.
#   irm https://raw.githubusercontent.com/Jacob-Rose/stray/main/install.ps1 | iex
# Installs to %LOCALAPPDATA%\Programs\stray and offers to add it to the user PATH.
# An older install (in Programs\rt, or called rt.exe) is moved there.
$ErrorActionPreference = 'Stop'
if (-not $env:STRAY_INSTALL_DIR) { $env:STRAY_INSTALL_DIR = $env:RT_INSTALL_DIR }   # the old names
if (-not $env:STRAY_UPDATE_REPO) { $env:STRAY_UPDATE_REPO = $env:RT_UPDATE_REPO }
$repo = if ($env:STRAY_UPDATE_REPO) { $env:STRAY_UPDATE_REPO } else { 'Jacob-Rose/stray' }
$dir = if ($env:STRAY_INSTALL_DIR) { $env:STRAY_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\stray' }
# Nothing here needs an administrator, unless $dir is somewhere like Program
# Files. Find that out before downloading or changing anything.
$me = [Security.Principal.WindowsIdentity]::GetCurrent()
$admin = ([Security.Principal.WindowsPrincipal]$me).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
try {
  [IO.Directory]::CreateDirectory($dir) | Out-Null
  $probe = Join-Path $dir ('.stray-update-' + [guid]::NewGuid())
  [IO.File]::WriteAllText($probe, '')
  [IO.File]::Delete($probe)
} catch {
  $why = $_.Exception.GetBaseException()
  if ($why -is [UnauthorizedAccessException] -and -not $admin) {
    throw "Installing to $dir needs administrator rights. Open PowerShell with 'Run as administrator' and run this again, or set STRAY_INSTALL_DIR to a folder of your own. Nothing was changed."
  }
  throw "Can't write to ${dir}: $($why.Message) Nothing was changed."
}
if ($admin) {
  # A standard user's "Run as administrator" is another account, with its own
  # LOCALAPPDATA, PATH and scheduled tasks.
  $session = (Get-Process -Id $PID).SessionId
  $desktop = Get-Process explorer -IncludeUserName -ErrorAction SilentlyContinue |
    Where-Object { $_.SessionId -eq $session -and $_.UserName } | Select-Object -First 1
  if ($desktop -and $desktop.UserName -ne $me.Name) {
    Write-Warning "This window runs as $($me.Name), but $($desktop.UserName) is logged in. Stray is installed per user, so this installs it for $($me.Name). To install it for $($desktop.UserName), use a normal PowerShell window."
  }
}
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$base = if ($env:STRAY_DOWNLOAD_BASE) { $env:STRAY_DOWNLOAD_BASE } else { "https://github.com/$repo/releases/latest/download" }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("stray-" + [guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
  Invoke-WebRequest -UseBasicParsing "$base/checksums.txt" -OutFile "$tmp\checksums.txt"
  foreach ($prog in 'stray', 'rt') {   # releases have called the program either
    $asset = "${prog}_windows_$arch.zip"
    $want = (Get-Content "$tmp\checksums.txt" | Where-Object { ($_ -split '\s+')[1] -eq $asset } | ForEach-Object { ($_ -split '\s+')[0] })
    if ($want) { break }
  }
  if (-not $want) { throw "the release has no build for windows/$arch" }
  Write-Host "Downloading $asset..."
  Invoke-WebRequest -UseBasicParsing "$base/$asset" -OutFile "$tmp\$asset"
  $got = (Get-FileHash -Algorithm SHA256 "$tmp\$asset").Hash.ToLower()
  if ($want -ne $got) { throw "checksum mismatch for $asset; not installing" }
  Expand-Archive -Path "$tmp\$asset" -DestinationPath "$tmp\x" -Force
  $exe = Join-Path $dir 'stray.exe'
  $old = @(Join-Path $dir 'rt.exe')
  if (-not $env:STRAY_INSTALL_DIR) { $old += 'rt.exe', 'stray.exe' | ForEach-Object { Join-Path $env:LOCALAPPDATA "Programs\rt\$_" } }
  foreach ($o in $old) { if (Test-Path $o) { $exe = $o; break } }   # update it where it is; finish-rename moves it
  if (Test-Path $exe) { Move-Item -Force $exe "$exe.old" }   # a running program can be renamed, not overwritten
  try { Copy-Item "$tmp\x\$prog.exe" $exe }
  catch {
    if (Test-Path "$exe.old") { Move-Item -Force "$exe.old" $exe }   # keep what worked
    throw
  }
  # Moves an install from before the name stray over: program, background task,
  # git hooks and saved data. Otherwise it does nothing.
  & $exe finish-rename
  $new = Join-Path $dir 'stray.exe'
  if ($LASTEXITCODE -eq 0 -and (Test-Path $new)) { $exe = $new }
  else { Write-Host 'Some of it still has its old name; stray update tries again.' }
  & $exe version
  # Offer (never force) to add $dir to the user PATH. Only typing `stray` in a
  # terminal needs it: the background task and git hooks use its full path.
  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (($userPath -split ';' | ForEach-Object { $_.TrimEnd('\') }) -notcontains $dir.TrimEnd('\')) {
    Write-Host ""
    Write-Host "$dir is not on your PATH, so 'stray' won't work as a command yet."
    $answer = ''
    if ([Environment]::UserInteractive -and -not [Console]::IsInputRedirected) {
      $answer = Read-Host "Add it to your user PATH? [y/N]"
    }
    if ($answer -match '^(y|yes)$') {
      $new = if ($userPath) { "$($userPath.TrimEnd(';'));$dir" } else { $dir }
      [Environment]::SetEnvironmentVariable('Path', $new, 'User')
      $env:Path = "$env:Path;$dir"   # this window too
      Write-Host "Added. New terminals will find stray (this one already does)."
    } else {
      Write-Host "Not changed. To add it later, run:"
      Write-Host "  [Environment]::SetEnvironmentVariable('Path', [Environment]::GetEnvironmentVariable('Path','User') + ';$dir', 'User')"
      Write-Host "or use the full path: & '$exe'"
    }
    Write-Host ""
  }
  Write-Host "Next: stray enroll <server-url> <code>; cd <repos folder>; stray add; stray service install"
} finally {
  Remove-Item -Recurse -Force $tmp
}
