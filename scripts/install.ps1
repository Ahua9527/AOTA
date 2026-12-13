$ErrorActionPreference = 'Stop'

# AOTA one-shot installer for Windows (PowerShell).
# Auto-detects architecture, verifies SHA-256, installs aota.exe, installs the
# embedded Agent Skill (--target auto), and optionally logs in when
# AOTA_SERVER and AOTA_TOKEN are set in the environment.

$Repo = if ($env:AOTA_REPO) { $env:AOTA_REPO } else { 'Ahua9527/AOTA' }
$Version = if ($env:AOTA_VERSION) { $env:AOTA_VERSION } else { 'latest' }
$InstallDir = if ($env:AOTA_INSTALL_DIR) { $env:AOTA_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\aota\bin' }
$SkillTarget = if ($env:AOTA_SKILL_TARGET) { $env:AOTA_SKILL_TARGET } else { 'auto' }

$BaseUrl = if ($Version -eq 'latest') {
  "https://github.com/$Repo/releases/latest/download"
} else {
  "https://github.com/$Repo/releases/download/$Version"
}

$ArchRaw = ''
try {
  $ArchRaw = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
} catch {
  $ArchRaw = "$env:PROCESSOR_ARCHITECTURE".ToLowerInvariant()
}

switch -Regex ($ArchRaw) {
  '^(x64|amd64|x86_64)$' { $Arch = 'amd64' }
  '^(arm64|aarch64)$'    { $Arch = 'arm64' }
  default                { throw "Unsupported Windows architecture: $ArchRaw" }
}

$Archive = "aota-windows-$Arch.zip"
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("aota-install-" + [System.Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $TmpDir -Force | Out-Null

try {
  $ArchivePath = Join-Path $TmpDir $Archive
  Write-Host "Downloading $Archive ($Version)..."
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Archive" -OutFile $ArchivePath

  $SumsPath = Join-Path $TmpDir 'SHA256SUMS'
  try {
    Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS" -OutFile $SumsPath
    $ExpectedLine = Get-Content $SumsPath | Where-Object { $_ -match "\s+\*?$([regex]::Escape($Archive))$" } | Select-Object -First 1
    if ($ExpectedLine) {
      $Expected = ($ExpectedLine -split '\s+')[0].ToLowerInvariant()
      $Actual = (Get-FileHash -Path $ArchivePath -Algorithm SHA256).Hash.ToLowerInvariant()
      if ($Expected -ne $Actual) {
        throw "SHA-256 verification failed for $Archive"
      }
    }
  } catch {
    if ($_.Exception.Message -like 'SHA-256 verification failed*') { throw }
  }

  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  Expand-Archive -Path $ArchivePath -DestinationPath $TmpDir -Force
  $BinPath = Join-Path $InstallDir 'aota.exe'
  Move-Item -Path (Join-Path $TmpDir 'aota.exe') -Destination $BinPath -Force

  $UserPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (-not $UserPath) { $UserPath = '' }
  $PathEntries = $UserPath -split ';' | Where-Object { $_ -ne '' }
  if ($PathEntries -notcontains $InstallDir) {
    [Environment]::SetEnvironmentVariable('Path', (($PathEntries + $InstallDir) -join ';'), 'User')
    $env:Path = "$InstallDir;$env:Path"
  }

  Write-Host ("Installed: " + (& $BinPath version))

  if ($env:AOTA_SKIP_SKILL -ne '1') {
    & $BinPath skill install --target $SkillTarget --force
  }

  if ($env:AOTA_SERVER -and $env:AOTA_TOKEN) {
    $env:AOTA_TOKEN | & $BinPath auth login --server $env:AOTA_SERVER --token-stdin
    & $BinPath doctor --json
  }
} finally {
  Remove-Item -Path $TmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
