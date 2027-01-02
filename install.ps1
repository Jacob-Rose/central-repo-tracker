# Install the latest Stray agent for this user on Windows.
#   irm https://raw.githubusercontent.com/Jacob-Rose/stray/main/install.ps1 | iex
# Installs to %LOCALAPPDATA%\Programs\rt and offers to add it to the user PATH.
# An older install, where the program is called rt.exe, is renamed.
$ErrorActionPreference = 'Stop'
if (-not $env:STRAY_INSTALL_DIR) { $env:STRAY_INSTALL_DIR = $env:RT_INSTALL_DIR }   # the old names
if (-not $env:STRAY_UPDATE_REPO) { $env:STRAY_UPDATE_REPO = $env:RT_UPDATE_REPO }
$repo = if ($env:STRAY_UPDATE_REPO) { $env:STRAY_UPDATE_REPO } else { 'Jacob-Rose/stray' }
$dir = if ($env:STRAY_INSTALL_DIR) { $env:STRAY_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\rt' }
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$base = if ($env:STRAY_DOWNLOAD_BASE) { $env:STRAY_DOWNLOAD_BASE } else { "https://github.com/$repo/releases/latest/download" }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("rt-" + [guid]::NewGuid())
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
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  $old = Join-Path $dir 'rt.exe'
  $exe = Join-Path $dir 'stray.exe'
  if (Test-Path $old) { $exe = $old }
  if (Test-Path $exe) { Move-Item -Force $exe "$exe.old" }   # a running program can be renamed, not overwritten
  Copy-Item "$tmp\x\$prog.exe" $exe
  if ($exe -eq $old) {
    # Moves the background task and git hooks over, then deletes rt.exe.
    & $old finish-rename
    if ($LASTEXITCODE -eq 0) { $exe = Join-Path $dir 'stray.exe' }
    else { Write-Host 'The program is still called rt.exe; both commands work.' }
  }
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
