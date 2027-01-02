# Install the latest rt (Stray agent) for this user on Windows.
#   irm https://raw.githubusercontent.com/Jacob-Rose/central-repo-tracker/main/install.ps1 | iex
# Installs to %LOCALAPPDATA%\Programs\rt and offers to add it to the user PATH.
# The program is rt.exe, and stray.cmd runs it.
$ErrorActionPreference = 'Stop'
$repo = if ($env:RT_UPDATE_REPO) { $env:RT_UPDATE_REPO } else { 'Jacob-Rose/central-repo-tracker' }
$dir = if ($env:RT_INSTALL_DIR) { $env:RT_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\rt' }
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$asset = "rt_windows_$arch.zip"
$base = "https://github.com/$repo/releases/latest/download"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("rt-" + [guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
  Write-Host "Downloading $asset..."
  Invoke-WebRequest -UseBasicParsing "$base/$asset" -OutFile "$tmp\$asset"
  Invoke-WebRequest -UseBasicParsing "$base/checksums.txt" -OutFile "$tmp\checksums.txt"
  $want = (Get-Content "$tmp\checksums.txt" | Where-Object { ($_ -split '\s+')[1] -eq $asset } | ForEach-Object { ($_ -split '\s+')[0] })
  $got = (Get-FileHash -Algorithm SHA256 "$tmp\$asset").Hash.ToLower()
  if (-not $want -or $want -ne $got) { throw "checksum mismatch for $asset; not installing" }
  Expand-Archive -Path "$tmp\$asset" -DestinationPath "$tmp\x" -Force
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  $exe = Join-Path $dir 'rt.exe'
  if (Test-Path $exe) { Move-Item -Force $exe "$exe.old" }   # a running rt.exe can be renamed, not overwritten
  Copy-Item "$tmp\x\rt.exe" $exe
  $cmd = Join-Path $dir 'stray.cmd'   # the same text as in internal/update/command.go
  if (-not (Test-Path $cmd)) { [IO.File]::WriteAllText($cmd, "@goto #_undefined_# 2>NUL || title %COMSPEC% & `"%~dp0rt.exe`" %*`r`n") }
  & $exe version
  # Offer (never force) to add $dir to the user PATH. Only typing `stray` in a
  # terminal needs it: the background task and git hooks use rt.exe's full path.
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
      Write-Host "or use the full path: & '$cmd'"
    }
    Write-Host ""
  }
  Write-Host "Next: stray enroll <server-url> <code>; cd <repos folder>; stray add; stray service install"
} finally {
  Remove-Item -Recurse -Force $tmp
}
