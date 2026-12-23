<#
.SYNOPSIS
  Offline/incremental enrichment and atomic replacement for a Hyper-V Windows 11
  golden template VHDX without re-running DISM + OOBE.

.DESCRIPTION
  Mounts a writable copy (staging VHDX) — or the template in place with -InPlace —
  to inject standard verification tools (full FFmpeg/ffprobe, Node.js LTS,
  PowerShell 7, auv) into C:\rc\tools\..., updates the offline guest Machine PATH,
  verifies curl.exe and VC++ 2015-2022 x64 runtime DLLs, optionally syncs host
  GPU-P HostDriverStore drivers, and configures popup-free sandbox policies
  (Windows Firewall disabled, Defender path exclusions, SmartScreen disabled,
  Toast/first-run notifications suppressed, UAC EnableLUA=0, NoLockScreen,
  AutoAdminLogon preserved).

  Before replacing the live template VHDX, verifies that no Hyper-V VM or
  differencing VHDX currently references it, backs up the previous template,
  atomically swaps the sealed read-only staging VHDX into place, and updates the
  .ready marker.

.EXAMPLE
  # Standard atomic upgrade (downloads latest tools to cache if not provided locally)
  .\scripts\enrich-template-vhdx.ps1 `
    -TemplateVhdx 'C:\rc-vm\win11-ltsc-template.vhdx' `
    -PodsDir 'C:\rc-vm\pods'

.EXAMPLE
  # Prepare staging VHDX while a live VM is still running, then swap later
  .\scripts\enrich-template-vhdx.ps1 `
    -TemplateVhdx 'C:\rc-vm\win11-ltsc-template.vhdx' `
    -FfmpegSource 'C:\Program Files\ffmpeg\bin' `
    -PwshSource 'C:\Program Files\PowerShell\7' `
    -AuvSource 'C:\path\to\auv.exe' `
    -StagingOnly

  # Once all VMs referencing the old template are deleted:
  .\scripts\enrich-template-vhdx.ps1 `
    -TemplateVhdx 'C:\rc-vm\win11-ltsc-template.vhdx' `
    -PodsDir 'C:\rc-vm\pods' `
    -SwapFromStaging
#>
[CmdletBinding()]
param(
  [string]$TemplateVhdx = 'C:\ProgramData\hyperv-vk\templates\win11-base.vhdx',
  [string]$StagingVhdx = '',
  [string]$BackupVhdx = '',
  [string]$PodsDir = '',
  [string]$GuestUser = 'agent',
  [string]$ToolsRoot = 'C:\rc\tools',
  [string]$BinDir = 'C:\rc\bin',
  [string]$ToolsCacheDir = 'C:\ProgramData\hyperv-vk\downloads\tools',
  [string]$FfmpegSource = '',
  [string]$FfmpegUrl = 'https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-win64-gpl.zip',
  [string]$NodeSource = '',
  [string]$NodeVersion = '',
  [string]$PwshSource = '',
  [string]$PwshVersion = '',
  [string]$AuvSource = '',
  [string]$AuvVersion = '',
  [switch]$InPlace,
  [switch]$StagingOnly,
  [switch]$SwapFromStaging,
  [switch]$SkipTools,
  [switch]$SkipPolicies,
  [switch]$SyncGpuDrivers,
  [switch]$RemoveBackupOnSuccess,
  [string]$LogFile = ''
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

if (($InPlace -and $StagingOnly) -or ($InPlace -and $SwapFromStaging) -or ($StagingOnly -and $SwapFromStaging)) {
  throw 'Switches -InPlace, -StagingOnly, and -SwapFromStaging are mutually exclusive.'
}

function Write-EnrichLog([string]$Message) {
  $line = "$(Get-Date -Format 'yyyy-MM-ddTHH:mm:ssK') [enrich-vhdx] $Message"
  Write-Host $line
  if ($LogFile) {
    $logDir = Split-Path -Parent $LogFile
    if ($logDir -and (-not (Test-Path $logDir))) {
      New-Item -ItemType Directory -Force -Path $logDir | Out-Null
    }
    Add-Content -Path $LogFile -Value $line -Encoding UTF8
  }
}

function Assert-Administrator {
  $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
  $principal = New-Object Security.Principal.WindowsPrincipal($identity)
  if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'enrich-template-vhdx.ps1 requires an elevated Administrator PowerShell session (needed for Mount-VHD, offline registry hive loading, and Hyper-V VM reference checks).'
  }
}

function Get-NormalizedPath([string]$Path) {
  if (-not $Path) { return '' }
  try {
    return [IO.Path]::GetFullPath($Path).TrimEnd('\')
  } catch {
    return $Path.TrimEnd('\')
  }
}

function Test-VhdxReferencesTemplate([string]$VhdxPath, [string]$NormalizedTemplate) {
  if (-not $VhdxPath -or (-not (Test-Path $VhdxPath))) { return $false }
  $cur = Get-NormalizedPath $VhdxPath
  if ($cur -ieq $NormalizedTemplate) { return $true }

  $seen = New-Object 'System.Collections.Generic.HashSet[string]' ([System.StringComparer]::OrdinalIgnoreCase)
  while ($cur -and $seen.Add($cur)) {
    try {
      $vhd = Get-VHD -Path $cur -ErrorAction Stop
    } catch {
      break
    }
    if (-not $vhd.ParentPath) { break }
    $parent = Get-NormalizedPath $vhd.ParentPath
    if ($parent -ieq $NormalizedTemplate) { return $true }
    $cur = $parent
  }
  return $false
}

function Assert-TemplateNotInUse([string]$TemplatePath, [string]$PodsDirectory) {
  $normTemplate = Get-NormalizedPath $TemplatePath
  $blockers = New-Object 'System.Collections.Generic.List[string]'

  $vms = @(Get-VM -ErrorAction Stop)
  foreach ($vm in $vms) {
    $drives = @(Get-VMHardDiskDrive -VMName $vm.Name -ErrorAction SilentlyContinue)
    foreach ($drv in $drives) {
      if (Test-VhdxReferencesTemplate -VhdxPath $drv.Path -NormalizedTemplate $normTemplate) {
        $blockers.Add("VM '$($vm.Name)' (State=$($vm.State)) via '$($drv.Path)'")
      }
    }
  }

  if ($PodsDirectory -and (Test-Path $PodsDirectory)) {
    $podVhdxs = @(Get-ChildItem -Path $PodsDirectory -Filter '*.vhdx' -File -ErrorAction SilentlyContinue)
    foreach ($f in $podVhdxs) {
      if (Test-VhdxReferencesTemplate -VhdxPath $f.FullName -NormalizedTemplate $normTemplate) {
        $entry = "Differencing VHDX '$($f.FullName)'"
        if (-not ($blockers | Where-Object { $_ -like "*$($f.FullName)*" })) {
          $blockers.Add($entry)
        }
      }
    }
  }

  if ($blockers.Count -gt 0) {
    $detail = ($blockers | ForEach-Object { "  - $_" }) -join "`n"
    throw "Refusing to modify/replace '$TemplatePath' because active Hyper-V VMs or differencing VHDXs still reference it:`n$detail`nDelete/stop those Pods/VMs first, or run with -StagingOnly to prepare '$StagingVhdx' safely without touching the live template."
  }
}

function Invoke-FileDownload([string]$Url, [string]$Destination) {
  $destDir = Split-Path -Parent $Destination
  if ($destDir -and (-not (Test-Path $destDir))) {
    New-Item -ItemType Directory -Force -Path $destDir | Out-Null
  }
  $tmp = "$Destination.part"
  if (Test-Path $tmp) { Remove-Item -Path $tmp -Force -ErrorAction SilentlyContinue }

  Write-EnrichLog "Downloading $Url -> $Destination"
  $curlExe = Get-Command 'curl.exe' -ErrorAction SilentlyContinue
  if ($curlExe) {
    & $curlExe.Source -fSL --retry 3 --retry-delay 2 -o $tmp $Url
    if ($LASTEXITCODE -ne 0) {
      Remove-Item -Path $tmp -Force -ErrorAction SilentlyContinue
      throw "curl.exe failed to download $Url (exit $LASTEXITCODE)"
    }
  } else {
    Invoke-WebRequest -Uri $Url -OutFile $tmp -UseBasicParsing
  }
  Move-Item -Path $tmp -Destination $Destination -Force
}

function Invoke-JsonGet([string]$Url) {
  $headers = @{ 'User-Agent' = 'hyperv-vk-enrich-template' }
  return Invoke-RestMethod -Uri $Url -Headers $headers -UseBasicParsing
}

function Expand-ArchiveClean([string]$ZipPath, [string]$DestDir) {
  if (Test-Path $DestDir) {
    Remove-Item -Path $DestDir -Recurse -Force
  }
  New-Item -ItemType Directory -Force -Path $DestDir | Out-Null

  # Prefer Windows built-in bsdtar (fast and avoids PS 5.1 / PS 7 Expand-Archive module overload conflicts).
  $tarExe = Get-Command 'tar.exe' -ErrorAction SilentlyContinue
  if ($tarExe) {
    & $tarExe.Source -xf $ZipPath -C $DestDir
    if ($LASTEXITCODE -eq 0) { return }
    Remove-Item -Path $DestDir -Recurse -Force -ErrorAction SilentlyContinue
    New-Item -ItemType Directory -Force -Path $DestDir | Out-Null
  }

  Add-Type -AssemblyName System.IO.Compression.FileSystem
  [System.IO.Compression.ZipFile]::ExtractToDirectory($ZipPath, $DestDir)
}

function Copy-DirectoryMirror([string]$SourceDir, [string]$DestDir, [string]$Label) {
  New-Item -ItemType Directory -Force -Path $DestDir | Out-Null
  & robocopy.exe $SourceDir $DestDir /MIR /NFL /NDL /NJH /NJS /NC /NS /NP | Out-Null
  if ($LASTEXITCODE -ge 8) {
    throw "robocopy ($Label) failed with exit code $LASTEXITCODE"
  }
  $global:LASTEXITCODE = 0
}

function Resolve-FfmpegTool([string]$Source, [string]$Url, [string]$CacheDir, [string]$WorkDir) {
  $binDir = $null
  if ($Source) {
    if (-not (Test-Path $Source)) { throw "FfmpegSource not found: $Source" }
    $item = Get-Item $Source
    if ($item.PSIsContainer) {
      if (Test-Path (Join-Path $Source 'ffmpeg.exe')) {
        $binDir = $Source
      } elseif (Test-Path (Join-Path $Source 'bin\ffmpeg.exe')) {
        $binDir = Join-Path $Source 'bin'
      } else {
        throw "FfmpegSource directory does not contain ffmpeg.exe: $Source"
      }
    } elseif ($item.Extension -ieq '.zip') {
      $extractDir = Join-Path $WorkDir 'ffmpeg'
      Expand-ArchiveClean -ZipPath $Source -DestDir $extractDir
      $exe = Get-ChildItem -Path $extractDir -Filter 'ffmpeg.exe' -Recurse -File | Select-Object -First 1
      if (-not $exe) { throw "ffmpeg.exe not found inside $Source" }
      $binDir = $exe.DirectoryName
    } else {
      throw "Unsupported FfmpegSource (expected directory or .zip): $Source"
    }
  } else {
    $zipPath = Join-Path $CacheDir 'ffmpeg-win64-gpl.zip'
    if (-not (Test-Path $zipPath)) {
      Invoke-FileDownload -Url $Url -Destination $zipPath
    } else {
      Write-EnrichLog "Using cached FFmpeg archive: $zipPath"
    }
    $extractDir = Join-Path $WorkDir 'ffmpeg'
    Expand-ArchiveClean -ZipPath $zipPath -DestDir $extractDir
    $exe = Get-ChildItem -Path $extractDir -Filter 'ffmpeg.exe' -Recurse -File | Select-Object -First 1
    if (-not $exe) { throw "ffmpeg.exe not found inside downloaded archive $zipPath" }
    $binDir = $exe.DirectoryName
  }

  $ffmpegExe = Join-Path $binDir 'ffmpeg.exe'
  $ffprobeExe = Join-Path $binDir 'ffprobe.exe'
  if (-not (Test-Path $ffmpegExe)) { throw "Missing ffmpeg.exe in $binDir" }
  if (-not (Test-Path $ffprobeExe)) { throw "Missing ffprobe.exe in $binDir" }

  Write-EnrichLog "Validating FFmpeg full-build capabilities ($ffmpegExe)..."
  $verLine = (& $ffmpegExe -version 2>&1 | Select-Object -First 1) -as [string]
  if ($LASTEXITCODE -ne 0) { throw "ffmpeg.exe -version failed (exit $LASTEXITCODE)" }
  $probeLine = (& $ffprobeExe -version 2>&1 | Select-Object -First 1) -as [string]
  if ($LASTEXITCODE -ne 0) { throw "ffprobe.exe -version failed (exit $LASTEXITCODE)" }

  $filters = (& $ffmpegExe -hide_banner -filters 2>&1) -join "`n"
  $devices = (& $ffmpegExe -hide_banner -devices 2>&1) -join "`n"
  $encoders = (& $ffmpegExe -hide_banner -encoders 2>&1) -join "`n"

  if ($filters -notmatch '\bdrawtext\b') { throw "FFmpeg build at $ffmpegExe is missing required filter 'drawtext' (use a full build such as BtbN win64-gpl or gyan.dev full)." }
  if ($filters -notmatch '\bass\b') { throw "FFmpeg build at $ffmpegExe is missing required filter 'ass'." }
  if ($devices -notmatch '\bgdigrab\b') { throw "FFmpeg build at $ffmpegExe is missing required device 'gdigrab'." }
  if ($encoders -notmatch '\blibx264rgb\b') { throw "FFmpeg build at $ffmpegExe is missing required encoder 'libx264rgb'." }

  return [PSCustomObject]@{
    BinDir         = $binDir
    FfmpegVersion  = $verLine.Trim()
    FfprobeVersion = $probeLine.Trim()
  }
}

function Resolve-NodeTool([string]$Source, [string]$Version, [string]$CacheDir, [string]$WorkDir) {
  $nodeDir = $null
  if ($Source) {
    if (-not (Test-Path $Source)) { throw "NodeSource not found: $Source" }
    $item = Get-Item $Source
    if ($item.PSIsContainer) {
      if (-not (Test-Path (Join-Path $Source 'node.exe'))) {
        throw "NodeSource directory does not contain node.exe: $Source"
      }
      $nodeDir = $Source
    } elseif ($item.Extension -ieq '.zip') {
      $extractDir = Join-Path $WorkDir 'nodejs'
      Expand-ArchiveClean -ZipPath $Source -DestDir $extractDir
      $exe = Get-ChildItem -Path $extractDir -Filter 'node.exe' -Recurse -File | Select-Object -First 1
      if (-not $exe) { throw "node.exe not found inside $Source" }
      $nodeDir = $exe.DirectoryName
    } else {
      throw "Unsupported NodeSource (expected directory or .zip): $Source"
    }
  } else {
    $resolvedVer = $Version
    if (-not $resolvedVer) {
      Write-EnrichLog 'Querying latest Node.js LTS version from nodejs.org...'
      $index = Invoke-JsonGet -Url 'https://nodejs.org/dist/index.json'
      $ltsEntry = $index | Where-Object { $_.lts } | Select-Object -First 1
      if (-not $ltsEntry) { throw 'Could not determine latest Node.js LTS version from nodejs.org/dist/index.json' }
      $resolvedVer = [string]$ltsEntry.version
    }
    if (-not $resolvedVer.StartsWith('v')) { $resolvedVer = "v$resolvedVer" }
    $zipName = "node-$resolvedVer-win-x64.zip"
    $zipPath = Join-Path $CacheDir $zipName
    if (-not (Test-Path $zipPath)) {
      Invoke-FileDownload -Url "https://nodejs.org/dist/$resolvedVer/$zipName" -Destination $zipPath
    } else {
      Write-EnrichLog "Using cached Node.js archive: $zipPath"
    }
    $extractDir = Join-Path $WorkDir 'nodejs'
    Expand-ArchiveClean -ZipPath $zipPath -DestDir $extractDir
    $exe = Get-ChildItem -Path $extractDir -Filter 'node.exe' -Recurse -File | Select-Object -First 1
    if (-not $exe) { throw "node.exe not found inside $zipPath" }
    $nodeDir = $exe.DirectoryName
  }

  $nodeExe = Join-Path $nodeDir 'node.exe'
  $ver = (& $nodeExe -v 2>&1 | Select-Object -First 1) -as [string]
  if ($LASTEXITCODE -ne 0) { throw "node.exe -v failed (exit $LASTEXITCODE)" }
  if (-not (Test-Path (Join-Path $nodeDir 'npm.cmd'))) {
    Write-EnrichLog "WARNING: npm.cmd not found in $nodeDir"
  }
  return [PSCustomObject]@{
    Dir     = $nodeDir
    Version = $ver.Trim()
  }
}

function Resolve-PwshTool([string]$Source, [string]$Version, [string]$CacheDir, [string]$WorkDir) {
  $pwshDir = $null
  if ($Source) {
    if (-not (Test-Path $Source)) { throw "PwshSource not found: $Source" }
    $item = Get-Item $Source
    if ($item.PSIsContainer) {
      if (-not (Test-Path (Join-Path $Source 'pwsh.exe'))) {
        throw "PwshSource directory does not contain pwsh.exe: $Source"
      }
      $pwshDir = $Source
    } elseif ($item.Extension -ieq '.zip') {
      $extractDir = Join-Path $WorkDir 'pwsh'
      Expand-ArchiveClean -ZipPath $Source -DestDir $extractDir
      $exe = Get-ChildItem -Path $extractDir -Filter 'pwsh.exe' -Recurse -File | Select-Object -First 1
      if (-not $exe) { throw "pwsh.exe not found inside $Source" }
      $pwshDir = $exe.DirectoryName
    } else {
      throw "Unsupported PwshSource (expected directory or .zip): $Source"
    }
  } else {
    $apiUrl = if ($Version) {
      $tag = if ($Version.StartsWith('v')) { $Version } else { "v$Version" }
      "https://api.github.com/repos/PowerShell/PowerShell/releases/tags/$tag"
    } else {
      'https://api.github.com/repos/PowerShell/PowerShell/releases/latest'
    }
    Write-EnrichLog "Querying PowerShell 7 release metadata ($apiUrl)..."
    $release = Invoke-JsonGet -Url $apiUrl
    $asset = $release.assets | Where-Object { $_.name -like 'PowerShell-*-win-x64.zip' } | Select-Object -First 1
    if (-not $asset) { throw "Could not find PowerShell-*-win-x64.zip in release $($release.tag_name)" }
    $zipPath = Join-Path $CacheDir $asset.name
    if (-not (Test-Path $zipPath)) {
      Invoke-FileDownload -Url $asset.browser_download_url -Destination $zipPath
    } else {
      Write-EnrichLog "Using cached PowerShell archive: $zipPath"
    }
    $extractDir = Join-Path $WorkDir 'pwsh'
    Expand-ArchiveClean -ZipPath $zipPath -DestDir $extractDir
    $exe = Get-ChildItem -Path $extractDir -Filter 'pwsh.exe' -Recurse -File | Select-Object -First 1
    if (-not $exe) { throw "pwsh.exe not found inside $zipPath" }
    $pwshDir = $exe.DirectoryName
  }

  $pwshExe = Join-Path $pwshDir 'pwsh.exe'
  $ver = (& $pwshExe --version 2>&1 | Select-Object -First 1) -as [string]
  if ($LASTEXITCODE -ne 0) { throw "pwsh.exe --version failed (exit $LASTEXITCODE)" }
  return [PSCustomObject]@{
    Dir     = $pwshDir
    Version = $ver.Trim()
  }
}

function Resolve-AuvTool([string]$Source, [string]$Version, [string]$CacheDir, [string]$WorkDir) {
  $auvExe = $null
  if ($Source) {
    if (-not (Test-Path $Source)) { throw "AuvSource not found: $Source" }
    $item = Get-Item $Source
    if ($item.PSIsContainer) {
      $cand = Join-Path $Source 'auv.exe'
      if (-not (Test-Path $cand)) { throw "AuvSource directory does not contain auv.exe: $Source" }
      $auvExe = $cand
    } elseif ($item.Extension -ieq '.exe') {
      $auvExe = $item.FullName
    } elseif ($item.Extension -ieq '.zip') {
      $extractDir = Join-Path $WorkDir 'auv'
      Expand-ArchiveClean -ZipPath $Source -DestDir $extractDir
      $exe = Get-ChildItem -Path $extractDir -Filter 'auv.exe' -Recurse -File | Select-Object -First 1
      if (-not $exe) { throw "auv.exe not found inside $Source" }
      $auvExe = $exe.FullName
    } else {
      throw "Unsupported AuvSource (expected .exe, directory, or .zip): $Source"
    }
  } else {
    $apiUrl = if ($Version) {
      $tag = if ($Version.StartsWith('v')) { $Version } else { "v$Version" }
      "https://api.github.com/repos/moeru-ai/auv/releases/tags/$tag"
    } else {
      'https://api.github.com/repos/moeru-ai/auv/releases/latest'
    }
    Write-EnrichLog "Querying moeru-ai/auv release metadata ($apiUrl)..."
    $release = Invoke-JsonGet -Url $apiUrl
    $asset = $release.assets | Where-Object { $_.name -like '*x86_64*windows*.zip' -or $_.name -like '*amd64*windows*.zip' } | Select-Object -First 1
    if (-not $asset) { throw "Could not find Windows x86_64 zip asset in moeru-ai/auv release $($release.tag_name)" }
    $zipPath = Join-Path $CacheDir "$($release.tag_name)-$($asset.name)"
    if (-not (Test-Path $zipPath)) {
      Invoke-FileDownload -Url $asset.browser_download_url -Destination $zipPath
    } else {
      Write-EnrichLog "Using cached auv archive: $zipPath"
    }
    $extractDir = Join-Path $WorkDir 'auv'
    Expand-ArchiveClean -ZipPath $zipPath -DestDir $extractDir
    $exe = Get-ChildItem -Path $extractDir -Filter 'auv.exe' -Recurse -File | Select-Object -First 1
    if (-not $exe) { throw "auv.exe not found inside $zipPath" }
    $auvExe = $exe.FullName
  }

  $ver = (& $auvExe --version 2>&1 | Select-Object -First 1) -as [string]
  if ($LASTEXITCODE -ne 0) { throw "auv.exe --version failed (exit $LASTEXITCODE)" }
  return [PSCustomObject]@{
    ExePath = $auvExe
    Version = $ver.Trim()
  }
}

function Set-OfflineRegValue(
  [string]$SubKeyPath,
  [string]$Name,
  [object]$Value,
  [Microsoft.Win32.RegistryValueKind]$Kind
) {
  $key = [Microsoft.Win32.Registry]::LocalMachine.CreateSubKey($SubKeyPath, $true)
  if (-not $key) { throw "Failed to open/create offline registry key: HKLM\$SubKeyPath" }
  try {
    $key.SetValue($Name, $Value, $Kind)
  } finally {
    $key.Close()
  }
}

function Get-OfflineRegValue([string]$SubKeyPath, [string]$Name, [switch]$RawExpandString) {
  $key = [Microsoft.Win32.Registry]::LocalMachine.OpenSubKey($SubKeyPath, $false)
  if (-not $key) { return $null }
  try {
    if ($RawExpandString) {
      return $key.GetValue($Name, $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    }
    return $key.GetValue($Name, $null)
  } finally {
    $key.Close()
  }
}

function Mount-OfflineHive([string]$HiveName, [string]$FilePath) {
  $out = & reg.exe load "HKLM\$HiveName" $FilePath 2>&1
  if ($LASTEXITCODE -ne 0) {
    throw "reg load HKLM\$HiveName ($FilePath) failed (exit $LASTEXITCODE): $out"
  }
}

function Dismount-OfflineHive([string]$HiveName) {
  for ($attempt = 1; $attempt -le 5; $attempt++) {
    [GC]::Collect()
    [GC]::WaitForPendingFinalizers()
    $out = & reg.exe unload "HKLM\$HiveName" 2>&1
    if ($LASTEXITCODE -eq 0) { return }
    Start-Sleep -Seconds 1
  }
  throw "reg unload HKLM\$HiveName failed after retries: $out"
}

function Apply-OfflineUserPopupPolicies([string]$UserHiveName) {
  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\PushNotifications" 'ToastEnabled' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\Notifications\Settings" 'NOC_GLOBAL_SETTING_ALLOW_NOTIFICATION_SOUND' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\Notifications\Settings" 'NOC_GLOBAL_SETTING_ALLOW_TOASTS_ABOVE_LOCK' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\AppHost" 'EnableWebContentEvaluation' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\AppHost" 'PreventOverride' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)

  $cdm = "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\ContentDeliveryManager"
  foreach ($val in @(
    'SubscribedContent-310093Enabled',
    'SubscribedContent-338388Enabled',
    'SubscribedContent-338389Enabled',
    'SubscribedContent-353698Enabled',
    'SystemPaneSuggestionsEnabled',
    'SoftLandingEnabled',
    'SilentInstalledAppsEnabled',
    'ContentDeliveryAllowed'
  )) {
    Set-OfflineRegValue $cdm $val 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  }

  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\UserProfileEngagement" 'ScoobeSystemSettingEnabled' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  Set-OfflineRegValue "$UserHiveName\Software\Microsoft\Windows\CurrentVersion\Explorer\Advanced" 'Start_IrisRecommendations' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
  Set-OfflineRegValue "$UserHiveName\Control Panel\Desktop" 'ScreenSaveActive' '0' ([Microsoft.Win32.RegistryValueKind]::String)
  Set-OfflineRegValue "$UserHiveName\Control Panel\Desktop" 'ScreenSaverIsSecure' '0' ([Microsoft.Win32.RegistryValueKind]::String)
}

function Invoke-AtomicSwap(
  [string]$LiveTemplatePath,
  [string]$StagingPath,
  [string]$BackupPath,
  [string]$PodsDirectory,
  [switch]$DeleteBackup
) {
  if (-not (Test-Path $StagingPath)) {
    throw "Staging VHDX not found: $StagingPath"
  }

  Write-EnrichLog "Checking that no active Hyper-V VMs or differencing VHDXs reference $LiveTemplatePath..."
  Assert-TemplateNotInUse -TemplatePath $LiveTemplatePath -PodsDirectory $PodsDirectory

  $oldSize = if (Test-Path $LiveTemplatePath) { (Get-Item $LiveTemplatePath).Length } else { 0 }
  $newSize = (Get-Item $StagingPath).Length

  $movedOld = $false
  try {
    if (Test-Path $LiveTemplatePath) {
      Write-EnrichLog "Backing up previous template: $LiveTemplatePath -> $BackupPath"
      Set-ItemProperty -Path $LiveTemplatePath -Name IsReadOnly -Value $false
      Move-Item -Path $LiveTemplatePath -Destination $BackupPath -Force
      Set-ItemProperty -Path $BackupPath -Name IsReadOnly -Value $true
      $movedOld = $true
    }

    Write-EnrichLog "Promoting staging VHDX: $StagingPath -> $LiveTemplatePath"
    Set-ItemProperty -Path $StagingPath -Name IsReadOnly -Value $false -ErrorAction SilentlyContinue
    Move-Item -Path $StagingPath -Destination $LiveTemplatePath -Force
    Set-ItemProperty -Path $LiveTemplatePath -Name IsReadOnly -Value $true
  } catch {
    if ($movedOld -and (-not (Test-Path $LiveTemplatePath)) -and (Test-Path $BackupPath)) {
      Write-EnrichLog "ERROR during swap; rolling back $BackupPath -> $LiveTemplatePath"
      Set-ItemProperty -Path $BackupPath -Name IsReadOnly -Value $false -ErrorAction SilentlyContinue
      Move-Item -Path $BackupPath -Destination $LiveTemplatePath -Force -ErrorAction SilentlyContinue
      Set-ItemProperty -Path $LiveTemplatePath -Name IsReadOnly -Value $true -ErrorAction SilentlyContinue
    }
    throw
  }

  $readyMarker = "$LiveTemplatePath.ready"
  Set-Content -Path $readyMarker -Value "$(Get-Date -Format 'o') enriched" -Encoding UTF8

  if ($DeleteBackup -and $movedOld -and (Test-Path $BackupPath)) {
    Write-EnrichLog "Removing backup template (-RemoveBackupOnSuccess): $BackupPath"
    Set-ItemProperty -Path $BackupPath -Name IsReadOnly -Value $false -ErrorAction SilentlyContinue
    Remove-Item -Path $BackupPath -Force
  }

  $oldGB = [math]::Round($oldSize / 1GB, 2)
  $newGB = [math]::Round($newSize / 1GB, 2)
  Write-EnrichLog "ATOMIC_SWAP_OK: $LiveTemplatePath (${oldGB} GB -> ${newGB} GB)"
  if ($movedOld -and (Test-Path $BackupPath)) {
    Write-EnrichLog "Backup retained at: $BackupPath (delete after E2E verification passes)"
  }
}

# --- Main ---
Assert-Administrator

$templateDir = Split-Path -Parent $TemplateVhdx
$templateBase = [IO.Path]::GetFileNameWithoutExtension($TemplateVhdx)
if (-not $StagingVhdx) {
  $StagingVhdx = Join-Path $templateDir "$templateBase.staging.vhdx"
}
if (-not $BackupVhdx) {
  $stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
  $BackupVhdx = Join-Path $templateDir "$templateBase.bak.$stamp.vhdx"
}

Write-EnrichLog "=== Starting Golden VHDX Enrichment (Template=$TemplateVhdx) ==="

if ($SwapFromStaging) {
  Invoke-AtomicSwap -LiveTemplatePath $TemplateVhdx -StagingPath $StagingVhdx -BackupPath $BackupVhdx -PodsDirectory $PodsDir -DeleteBackup:$RemoveBackupOnSuccess
  exit 0
}

if (-not (Test-Path $TemplateVhdx)) {
  throw "Template VHDX not found: $TemplateVhdx"
}

if ($InPlace) {
  Assert-TemplateNotInUse -TemplatePath $TemplateVhdx -PodsDirectory $PodsDir
}

# 1. Resolve and validate all verification tools on the host before touching the VHDX.
$workDir = Join-Path ([IO.Path]::GetTempPath()) ("hyperv-vk-enrich-" + [Guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Force -Path $workDir | Out-Null
$resolvedTools = @{}

try {
  if (-not $SkipTools) {
    if (-not (Test-Path $ToolsCacheDir)) {
      New-Item -ItemType Directory -Force -Path $ToolsCacheDir | Out-Null
    }
    $resolvedTools.Ffmpeg = Resolve-FfmpegTool -Source $FfmpegSource -Url $FfmpegUrl -CacheDir $ToolsCacheDir -WorkDir $workDir
    $resolvedTools.Node   = Resolve-NodeTool   -Source $NodeSource   -Version $NodeVersion -CacheDir $ToolsCacheDir -WorkDir $workDir
    $resolvedTools.Pwsh   = Resolve-PwshTool   -Source $PwshSource   -Version $PwshVersion -CacheDir $ToolsCacheDir -WorkDir $workDir
    $resolvedTools.Auv    = Resolve-AuvTool    -Source $AuvSource    -Version $AuvVersion  -CacheDir $ToolsCacheDir -WorkDir $workDir

    Write-EnrichLog "Resolved tools:"
    Write-EnrichLog "  ffmpeg : $($resolvedTools.Ffmpeg.FfmpegVersion)"
    Write-EnrichLog "  ffprobe: $($resolvedTools.Ffmpeg.FfprobeVersion)"
    Write-EnrichLog "  node   : $($resolvedTools.Node.Version)"
    Write-EnrichLog "  pwsh   : $($resolvedTools.Pwsh.Version)"
    Write-EnrichLog "  auv    : $($resolvedTools.Auv.Version)"
  }

  # 2. Prepare target VHDX (staging copy or in-place).
  $targetVhdx = $TemplateVhdx
  if (-not $InPlace) {
    $srcItem = Get-Item $TemplateVhdx
    $driveRoot = [IO.Path]::GetPathRoot((Get-NormalizedPath $StagingVhdx)).TrimEnd('\').TrimEnd(':')
    $psDrive = Get-PSDrive -Name $driveRoot -ErrorAction SilentlyContinue
    $requiredBytes = $srcItem.Length + (4GB)
    if ($psDrive -and $psDrive.Free -lt $requiredBytes) {
      throw "Insufficient free space on ${driveRoot}: ($([math]::Round($psDrive.Free/1GB,2)) GB free, need at least $([math]::Round($requiredBytes/1GB,2)) GB for staging copy)."
    }

    if (Test-Path $StagingVhdx) {
      Write-EnrichLog "Removing previous staging VHDX: $StagingVhdx"
      Dismount-VHD -Path $StagingVhdx -ErrorAction SilentlyContinue
      Set-ItemProperty -Path $StagingVhdx -Name IsReadOnly -Value $false -ErrorAction SilentlyContinue
      Remove-Item -Path $StagingVhdx -Force
    }

    Write-EnrichLog "Copying template to staging VHDX ($([math]::Round($srcItem.Length/1GB,2)) GB): $StagingVhdx"
    Copy-Item -Path $TemplateVhdx -Destination $StagingVhdx -Force
    Set-ItemProperty -Path $StagingVhdx -Name IsReadOnly -Value $false
    $targetVhdx = $StagingVhdx
  } else {
    Set-ItemProperty -Path $targetVhdx -Name IsReadOnly -Value $false
  }

  # 3. Mount VHDX and locate OS partition.
  Write-EnrichLog "Mounting VHDX: $targetVhdx"
  $disk = Mount-VHD -Path $targetVhdx -Passthru | Get-Disk
  $sysHive = "HVVK_SYS_$PID"
  $swHive = "HVVK_SW_$PID"
  $userHive = "HVVK_USR_$PID"
  $defHive = "HVVK_DEF_$PID"
  $loadedHives = New-Object 'System.Collections.Generic.List[string]'

  try {
    $osPart = Get-Partition -DiskNumber $disk.Number | Where-Object { $_.Type -eq 'Basic' -and $_.Size -gt 10GB } | Select-Object -First 1
    if (-not $osPart) {
      throw "Could not locate Windows OS partition (>10GB Basic) inside $targetVhdx"
    }
    if (-not $osPart.DriveLetter) {
      $osPart | Add-PartitionAccessPath -AssignDriveLetter
      $osPart = Get-Partition -DiskNumber $disk.Number -PartitionNumber $osPart.PartitionNumber
    }
    $osLetter = $osPart.DriveLetter
    if (-not (Test-Path "${osLetter}:\Windows\System32\config\SOFTWARE")) {
      throw "Mounted partition ${osLetter}: does not appear to be a Windows OS volume"
    }
    Write-EnrichLog "Mounted OS partition at ${osLetter}:"

    # 3a. Inject verification tools into C:\rc\tools\...
    $guestToolsRel = $ToolsRoot -replace '^[A-Za-z]:\\', ''
    $guestBinRel = $BinDir -replace '^[A-Za-z]:\\', ''
    $guestToolsRoot = Join-Path "${osLetter}:\" $guestToolsRel
    $guestBinDir = Join-Path "${osLetter}:\" $guestBinRel
    New-Item -ItemType Directory -Force -Path $guestToolsRoot, $guestBinDir | Out-Null

    $pathEntriesToAdd = New-Object 'System.Collections.Generic.List[string]'
    $pathEntriesToAdd.Add($BinDir)

    if (-not $SkipTools) {
      $ffmpegDest = Join-Path $guestToolsRoot 'ffmpeg\bin'
      New-Item -ItemType Directory -Force -Path $ffmpegDest | Out-Null
      Write-EnrichLog "Injecting FFmpeg/ffprobe -> $ffmpegDest"
      Copy-Item -Path (Join-Path $resolvedTools.Ffmpeg.BinDir 'ffmpeg.exe') -Destination $ffmpegDest -Force
      Copy-Item -Path (Join-Path $resolvedTools.Ffmpeg.BinDir 'ffprobe.exe') -Destination $ffmpegDest -Force
      Get-ChildItem -Path $resolvedTools.Ffmpeg.BinDir -Filter '*.dll' -File -ErrorAction SilentlyContinue | ForEach-Object {
        Copy-Item -Path $_.FullName -Destination $ffmpegDest -Force
      }
      $pathEntriesToAdd.Add((Join-Path $ToolsRoot 'ffmpeg\bin'))

      $nodeDest = Join-Path $guestToolsRoot 'nodejs'
      Write-EnrichLog "Injecting Node.js ($($resolvedTools.Node.Version)) -> $nodeDest"
      Copy-DirectoryMirror -SourceDir $resolvedTools.Node.Dir -DestDir $nodeDest -Label 'nodejs'
      $pathEntriesToAdd.Add((Join-Path $ToolsRoot 'nodejs'))

      $pwshDest = Join-Path $guestToolsRoot 'pwsh'
      Write-EnrichLog "Injecting PowerShell 7 ($($resolvedTools.Pwsh.Version)) -> $pwshDest"
      Copy-DirectoryMirror -SourceDir $resolvedTools.Pwsh.Dir -DestDir $pwshDest -Label 'pwsh'
      $pathEntriesToAdd.Add((Join-Path $ToolsRoot 'pwsh'))

      $auvDest = Join-Path $guestToolsRoot 'auv'
      New-Item -ItemType Directory -Force -Path $auvDest | Out-Null
      Write-EnrichLog "Injecting auv ($($resolvedTools.Auv.Version)) -> $auvDest"
      Copy-Item -Path $resolvedTools.Auv.ExePath -Destination (Join-Path $auvDest 'auv.exe') -Force
      $pathEntriesToAdd.Add((Join-Path $ToolsRoot 'auv'))

      $manifest = [ordered]@{
        enrichedAt = (Get-Date -Format 'o')
        tools      = [ordered]@{
          ffmpeg  = $resolvedTools.Ffmpeg.FfmpegVersion
          ffprobe = $resolvedTools.Ffmpeg.FfprobeVersion
          node    = $resolvedTools.Node.Version
          pwsh    = $resolvedTools.Pwsh.Version
          auv     = $resolvedTools.Auv.Version
        }
      }
      Set-Content -Path (Join-Path $guestToolsRoot 'manifest.json') -Value ($manifest | ConvertTo-Json -Depth 4) -Encoding UTF8
    }

    # 3b. Verify curl.exe & VC++ 2015-2022 x64 runtime DLLs.
    $guestCurl = "${osLetter}:\Windows\System32\curl.exe"
    if (-not (Test-Path $guestCurl)) {
      throw "Expected built-in curl.exe missing from guest image: $guestCurl"
    }
    Write-EnrichLog "Verified built-in curl.exe ($((Get-Item $guestCurl).Length) bytes)"

    $vcDlls = @(
      'vcruntime140.dll',
      'vcruntime140_1.dll',
      'vcruntime140_threads.dll',
      'msvcp140.dll',
      'msvcp140_1.dll',
      'msvcp140_2.dll',
      'msvcp140_atomic_wait.dll',
      'msvcp140_codecvt_ids.dll',
      'concrt140.dll',
      'vcomp140.dll'
    )
    $vcCopied = 0
    $vcPresent = 0
    foreach ($dll in $vcDlls) {
      $dstDll = "${osLetter}:\Windows\System32\$dll"
      if (-not (Test-Path $dstDll)) {
        $srcDll = Join-Path 'C:\Windows\System32' $dll
        if (Test-Path $srcDll) {
          Copy-Item -Path $srcDll -Destination $dstDll -Force
          $vcCopied++
          $vcPresent++
        } else {
          Write-EnrichLog "WARNING: VC++ runtime DLL missing in both guest and host: $dll"
        }
      } else {
        $vcPresent++
      }
    }
    Write-EnrichLog "Verified VC++ 2015-2022 x64 runtime DLLs: $vcPresent/$($vcDlls.Count) present ($vcCopied newly copied from host)."

    # 3c. Optional GPU-P HostDriverStore sync into golden template.
    if ($SyncGpuDrivers) {
      $partGpus = @(Get-VMHostPartitionableGpu -ErrorAction SilentlyContinue)
      $selectedGpu = $partGpus | Where-Object { $_.Name -like '*VEN_10DE*' } | Select-Object -First 1
      if (-not $selectedGpu) { $selectedGpu = $partGpus | Select-Object -First 1 }
      if ($selectedGpu) {
        Write-EnrichLog "Syncing host GPU-P drivers for $($selectedGpu.Name)..."
        $driverFolders = New-Object 'System.Collections.Generic.HashSet[string]' ([System.StringComparer]::OrdinalIgnoreCase)
        $venDevMatch = [regex]::Match($selectedGpu.Name, 'VEN_[0-9A-Fa-f]{4}&DEV_[0-9A-Fa-f]{4}')
        $controllers = @(Get-CimInstance -ClassName Win32_VideoController -ErrorAction SilentlyContinue)
        $matchedControllers = @()
        if ($venDevMatch.Success) {
          $matchedControllers = @($controllers | Where-Object { $_.PNPDeviceID -like "*$($venDevMatch.Value)*" })
        }
        if ($matchedControllers.Count -eq 0 -and $selectedGpu.Name -like '*VEN_10DE*') {
          $matchedControllers = @($controllers | Where-Object { $_.PNPDeviceID -like '*VEN_10DE*' })
        }
        foreach ($ctrl in $matchedControllers) {
          if (-not $ctrl.InstalledDisplayDrivers) { continue }
          foreach ($drvPath in ($ctrl.InstalledDisplayDrivers -split ',')) {
            $m = [regex]::Match($drvPath.Trim(), 'DriverStore\\FileRepository\\([^\\]+)', [System.Text.RegularExpressions.RegexOptions]::IgnoreCase)
            if ($m.Success) { $null = $driverFolders.Add($m.Groups[1].Value) }
          }
        }
        foreach ($drvFolder in $driverFolders) {
          $drvSrc = Join-Path 'C:\Windows\System32\DriverStore\FileRepository' $drvFolder
          $destRepo = "${osLetter}:\Windows\System32\HostDriverStore\FileRepository\$drvFolder"
          if (Test-Path $drvSrc) {
            Copy-DirectoryMirror -SourceDir $drvSrc -DestDir $destRepo -Label "HostDriverStore:$drvFolder"
          }
        }
        if ($selectedGpu.Name -like '*VEN_10DE*') {
          Copy-Item 'C:\Windows\System32\nv*.dll' "${osLetter}:\Windows\System32\" -Force -ErrorAction SilentlyContinue
        }
      } else {
        Write-EnrichLog 'No host partitionable GPU detected; skipping -SyncGpuDrivers.'
      }
    }

    # 3d. Offline Registry Updates: Machine PATH + popup-free sandbox policies.
    Write-EnrichLog 'Loading offline SYSTEM and SOFTWARE registry hives...'
    Mount-OfflineHive -HiveName $sysHive -FilePath "${osLetter}:\Windows\System32\config\SYSTEM"
    $loadedHives.Add($sysHive)
    Mount-OfflineHive -HiveName $swHive -FilePath "${osLetter}:\Windows\System32\config\SOFTWARE"
    $loadedHives.Add($swHive)

    $currentCsNum = Get-OfflineRegValue -SubKeyPath "$sysHive\Select" -Name 'Current'
    if (-not $currentCsNum) { $currentCsNum = 1 }
    $controlSet = ('ControlSet{0:D3}' -f [int]$currentCsNum)
    Write-EnrichLog "Active offline ControlSet: $controlSet"

    # Update Machine PATH (REG_EXPAND_SZ, preserving %SystemRoot% unexpanded)
    $envKeyPath = "$sysHive\$controlSet\Control\Session Manager\Environment"
    $existingPath = [string](Get-OfflineRegValue -SubKeyPath $envKeyPath -Name 'Path' -RawExpandString)
    $segments = New-Object 'System.Collections.Generic.List[string]'
    $seenSegs = New-Object 'System.Collections.Generic.HashSet[string]' ([System.StringComparer]::OrdinalIgnoreCase)
    foreach ($seg in ($existingPath -split ';')) {
      $trimmed = $seg.Trim()
      if ($trimmed -and $seenSegs.Add($trimmed.TrimEnd('\'))) {
        $segments.Add($trimmed)
      }
    }
    foreach ($add in $pathEntriesToAdd) {
      $trimmed = $add.Trim()
      if ($trimmed -and $seenSegs.Add($trimmed.TrimEnd('\'))) {
        $segments.Add($trimmed)
      }
    }
    $updatedPath = $segments -join ';'
    Set-OfflineRegValue -SubKeyPath $envKeyPath -Name 'Path' -Value $updatedPath -Kind ([Microsoft.Win32.RegistryValueKind]::ExpandString)
    Write-EnrichLog "Updated guest Machine PATH: $updatedPath"

    if (-not $SkipPolicies) {
      Write-EnrichLog 'Applying offline popup-free sandbox policies (Firewall, Defender exclusions, SmartScreen, Toasts, UAC, NoLockScreen)...'

      # 1) Disable Windows Firewall across all 3 profiles (service config + policy)
      foreach ($profile in @('DomainProfile', 'StandardProfile', 'PublicProfile')) {
        $fwKey = "$sysHive\$controlSet\Services\SharedAccess\Parameters\FirewallPolicy\$profile"
        Set-OfflineRegValue $fwKey 'EnableFirewall' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
        Set-OfflineRegValue $fwKey 'DisableNotifications' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      }
      foreach ($polProfile in @('DomainProfile', 'PrivateProfile', 'PublicProfile')) {
        $fwPolKey = "$swHive\Policies\Microsoft\WindowsFirewall\$polProfile"
        Set-OfflineRegValue $fwPolKey 'EnableFirewall' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
        Set-OfflineRegValue $fwPolKey 'DisableNotifications' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      }

      # 2) Windows Defender path exclusions (Group Policy registry keys) + notification suppression
      $defenderExclKey = "$swHive\Policies\Microsoft\Windows Defender\Exclusions"
      Set-OfflineRegValue $defenderExclKey 'Exclusions_Paths' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      $defenderExclPathsKey = "$defenderExclKey\Paths"
      $exclusionPaths = @(
        'C:\rc',
        'C:\home',
        "C:\Users\$GuestUser",
        'C:\Windows\Temp',
        'C:\ProgramData\hyperv-vk'
      )
      foreach ($excl in $exclusionPaths) {
        Set-OfflineRegValue $defenderExclPathsKey $excl '0' ([Microsoft.Win32.RegistryValueKind]::String)
      }
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows Defender\UX Configuration" 'Notification_Suppress' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows Defender Security Center\Notifications" 'DisableNotifications' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows Defender Security Center\Notifications" 'DisableEnhancedNotifications' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)

      # 3) Disable SmartScreen prompts & Edge first-run prompts
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\System" 'EnableSmartScreen' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Microsoft\Windows\CurrentVersion\Explorer" 'SmartScreenEnabled' 'Off' ([Microsoft.Win32.RegistryValueKind]::String)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows Defender\SmartScreen" 'ConfigureAppInstallControlEnabled' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows Defender\SmartScreen" 'ConfigureAppInstallControl' 'Anywhere' ([Microsoft.Win32.RegistryValueKind]::String)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Edge" 'SmartScreenEnabled' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Edge" 'HideFirstRunExperience' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Edge" 'DefaultBrowserSettingEnabled' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)

      # 4) Suppress Toast notifications, first-run tips, consumer features, and privacy popups
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\Explorer" 'DisableNotificationCenter' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\CurrentVersion\PushNotifications" 'NoToastApplicationNotification' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\CurrentVersion\PushNotifications" 'NoCloudApplicationNotification' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\CloudContent" 'DisableWindowsConsumerFeatures' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\CloudContent" 'DisableSoftLanding' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\CloudContent" 'DisableCloudOptimizedContent' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\OOBE" 'DisablePrivacyExperience' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\DataCollection" 'DoNotShowFeedbackNotifications' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)

      # 5) Verify/enforce UAC (EnableLUA=0), NoLockScreen, and AutoAdminLogon
      $uacKey = "$swHive\Microsoft\Windows\CurrentVersion\Policies\System"
      Set-OfflineRegValue $uacKey 'EnableLUA' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue $uacKey 'ConsentPromptBehaviorAdmin' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue $uacKey 'PromptOnSecureDesktop' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue $uacKey 'InactivityTimeoutSecs' 0 ([Microsoft.Win32.RegistryValueKind]::DWord)
      Set-OfflineRegValue "$swHive\Policies\Microsoft\Windows\Personalization" 'NoLockScreen' 1 ([Microsoft.Win32.RegistryValueKind]::DWord)

      $winlogonKey = "$swHive\Microsoft\Windows NT\CurrentVersion\Winlogon"
      Set-OfflineRegValue $winlogonKey 'AutoAdminLogon' '1' ([Microsoft.Win32.RegistryValueKind]::String)
      Set-OfflineRegValue $winlogonKey 'DefaultUserName' $GuestUser ([Microsoft.Win32.RegistryValueKind]::String)
      $existingPass = Get-OfflineRegValue -SubKeyPath $winlogonKey -Name 'DefaultPassword'
      if (-not $existingPass) {
        Write-EnrichLog "WARNING: Winlogon DefaultPassword is empty for '$GuestUser'; ensure AutoAdminLogon credentials were configured during firstboot."
      } else {
        Write-EnrichLog "Verified Winlogon AutoAdminLogon=1 DefaultUserName=$GuestUser (DefaultPassword present)."
      }

      # 6) Per-user notification & first-run prompt suppression (guest user + Default profile)
      $guestNtUser = "${osLetter}:\Users\$GuestUser\NTUSER.DAT"
      if (Test-Path $guestNtUser) {
        Mount-OfflineHive -HiveName $userHive -FilePath $guestNtUser
        $loadedHives.Add($userHive)
        Apply-OfflineUserPopupPolicies -UserHiveName $userHive
      } else {
        Write-EnrichLog "Note: $guestNtUser not present yet; skipping guest NTUSER.DAT policy injection."
      }

      $defNtUser = "${osLetter}:\Users\Default\NTUSER.DAT"
      if (Test-Path $defNtUser) {
        Mount-OfflineHive -HiveName $defHive -FilePath $defNtUser
        $loadedHives.Add($defHive)
        Apply-OfflineUserPopupPolicies -UserHiveName $defHive
      }
    }
  } finally {
    # Unload hives in reverse order before dismounting VHDX.
    for ($i = $loadedHives.Count - 1; $i -ge 0; $i--) {
      $h = $loadedHives[$i]
      try {
        Dismount-OfflineHive -HiveName $h
      } catch {
        Write-EnrichLog "WARNING: failed to unload hive HKLM\$h : $($_.Exception.Message)"
      }
    }
    Write-EnrichLog "Dismounting VHDX: $targetVhdx"
    Dismount-VHD -Path $targetVhdx -ErrorAction SilentlyContinue
  }

  # 4. Compact VHDX (best-effort) and seal as read-only.
  try {
    Write-EnrichLog "Optimizing VHDX ($targetVhdx)..."
    Optimize-VHD -Path $targetVhdx -Mode Full -ErrorAction Stop
  } catch {
    Write-EnrichLog "Note: Optimize-VHD skipped ($($_.Exception.Message))"
  }

  Set-ItemProperty -Path $targetVhdx -Name IsReadOnly -Value $true
  $finalGB = [math]::Round((Get-Item $targetVhdx).Length / 1GB, 2)

  if ($InPlace) {
    Write-EnrichLog "TEMPLATE_ENRICHED_INPLACE_OK: $targetVhdx (${finalGB} GB, ReadOnly=True)"
  } elseif ($StagingOnly) {
    Write-EnrichLog "STAGING_ENRICHED_OK: $targetVhdx (${finalGB} GB, ReadOnly=True)"
    Write-EnrichLog "Run with -SwapFromStaging when no active VMs reference $TemplateVhdx to promote atomically."
  } else {
    Invoke-AtomicSwap -LiveTemplatePath $TemplateVhdx -StagingPath $StagingVhdx -BackupPath $BackupVhdx -PodsDirectory $PodsDir -DeleteBackup:$RemoveBackupOnSuccess
  }
} finally {
  if (Test-Path $workDir) {
    Remove-Item -Path $workDir -Recurse -Force -ErrorAction SilentlyContinue
  }
}
