<#
.SYNOPSIS
  Builds a sealed, read-only Windows 11 Generation 2 Hyper-V template VHDX
  (with OpenSSH, AutoAdminLogon, KVP static networking, VC++ x64 runtime, and
  optional GPU-P HostDriverStore) and installs hyperv-vk as a WinSW service.
#>
[CmdletBinding()]
param(
  [string]$InstallDir = 'C:\ProgramData\hyperv-vk',
  [string]$IsoPath = 'C:\ProgramData\hyperv-vk\downloads\win11.iso',
  [string]$TemplateVhdx = 'C:\ProgramData\hyperv-vk\templates\win11-base.vhdx',
  [string]$PodsDir = 'C:\ProgramData\hyperv-vk\pods',
  [string]$DataDisksDir = 'C:\ProgramData\hyperv-vk\data',
  [string]$DataDiskMode = 'off',
  [int]$DefaultDataDiskGB = 20,
  [string]$OpenSshZip = 'C:\ProgramData\hyperv-vk\downloads\OpenSSH-Win64.zip',
  [string]$VcRedistExe = 'C:\ProgramData\hyperv-vk\downloads\vc_redist.x64.exe',
  [string]$WinSwExe = 'C:\ProgramData\hyperv-vk\downloads\WinSW-x64.exe',
  [string]$SshPubKeyPath = 'C:\ProgramData\hyperv-vk\ssh\guest_ed25519.pub',
  [string]$SshPrivateKeyPath = 'C:\ProgramData\hyperv-vk\ssh\guest_ed25519',
  [string]$VSwitch = 'hyperv-vk-vswitch',
  [string]$NodeName = "$($env:COMPUTERNAME.ToLower())-hyperv",
  [string]$NodeIP = '10.240.0.1',
  [int]$ListenPort = 10251,
  [string]$SubnetPrefix = '10.240.0',
  [string]$GatewayIP = '10.240.0.1',
  [string]$DnsIP = '10.240.0.2',
  [string]$FallbackDns = '',
  [string]$GuestUser = 'agent',
  [string]$GuestPassword = '',
  [string]$TimeZone = 'UTC',
  [int]$TemplateSizeGB = 40,
  [int]$WimIndex = 1,
  [string]$GpuPartition = 'auto',
  # 12GB+ discrete GPUs (e.g. RTX 4070) require 3GB low / 32GB high MMIO apertures; 8GB high MMIO can hang UEFI boot.
  [int]$GpuLowMmioGB = 3,
  [int]$GpuHighMmioGB = 32,
  [switch]$EnableTpm,
  [string]$ToolsCacheDir = 'C:\ProgramData\hyperv-vk\downloads\tools',
  [string]$FfmpegSource = '',
  [string]$NodeSource = '',
  [string]$PwshSource = '',
  [string]$AuvSource = '',
  [switch]$SkipVerificationTools,
  [string]$ClientAuth = 'require-and-verify',
  [string]$KubeletAuth = 'webhook',
  [string]$ServiceName = 'hyperv-vk',
  [switch]$ForceRebuildTemplate,
  [switch]$SkipServiceInstall
)

$ErrorActionPreference = 'Stop'
$templateDir = Split-Path -Parent $TemplateVhdx
$logFile = Join-Path $InstallDir 'setup.log'
$initDirs = @($InstallDir, $templateDir, $PodsDir)
if ($DataDisksDir) { $initDirs += $DataDisksDir }
New-Item -ItemType Directory -Force -Path $initDirs | Out-Null

function Write-SetupLog([string]$Message) {
  $line = "$(Get-Date -Format 'yyyy-MM-ddTHH:mm:ssK') $Message"
  Write-Host $line
  Add-Content -Path $logFile -Value $line -Encoding UTF8
}

function New-RandomPassword {
  $chars = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!@#$%^*'
  $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
  $bytes = New-Object byte[] 20
  $rng.GetBytes($bytes)
  $out = -join ($bytes | ForEach-Object { $chars[$_ % $chars.Length] })
  return "Hv!9$out"
}

Write-SetupLog "=== Starting hyperv-vk Setup (Node=$NodeName) ==="

$templateDoneMarker = "$TemplateVhdx.ready"
if ($ForceRebuildTemplate -and (Test-Path $templateDoneMarker)) {
  Remove-Item -Path $templateDoneMarker -Force
}

if (-not (Test-Path $templateDoneMarker)) {
  if (-not (Test-Path $IsoPath)) { throw "Missing Windows ISO: $IsoPath" }
  if (-not (Test-Path $OpenSshZip)) { throw "Missing OpenSSH zip: $OpenSshZip" }
  if (-not (Test-Path $SshPubKeyPath)) { throw "Missing SSH pubkey: $SshPubKeyPath" }

  if (-not $GuestPassword) {
    $GuestPassword = New-RandomPassword
    Write-SetupLog "Generated random AutoAdminLogon password for guest user '$GuestUser'."
  }

  $prepVmName = 'hyperv-vk-template-prep'
  $oldPrep = Get-VM -Name $prepVmName -ErrorAction SilentlyContinue
  if ($oldPrep) {
    Write-SetupLog "Removing stale $prepVmName VM..."
    if ($oldPrep.State -ne 'Off') { Stop-VM -Name $prepVmName -TurnOff -Force }
    Remove-VM -Name $prepVmName -Force
  }
  if (Test-Path $TemplateVhdx) {
    Write-SetupLog "Removing stale incomplete template VHDX..."
    Set-ItemProperty -Path $TemplateVhdx -Name IsReadOnly -Value $false -ErrorAction SilentlyContinue
    Dismount-VHD -Path $TemplateVhdx -ErrorAction SilentlyContinue
    Remove-Item -Path $TemplateVhdx -Force
  }

  Write-SetupLog "Mounting Windows ISO ($IsoPath)..."
  $isoImg = Mount-DiskImage -ImagePath $IsoPath -PassThru
  Start-Sleep -Seconds 2
  $isoDrive = ($isoImg | Get-Volume).DriveLetter
  if (-not $isoDrive) { throw "Failed to determine mounted ISO drive letter" }
  $wimPath = "${isoDrive}:\sources\install.wim"
  if (-not (Test-Path $wimPath)) { $wimPath = "${isoDrive}:\sources\install.esd" }
  if (-not (Test-Path $wimPath)) { throw "Could not find install.wim/esd on ${isoDrive}:" }
  Write-SetupLog "Found WIM: $wimPath"

  try {
    Write-SetupLog "Creating ${TemplateSizeGB}GB dynamic Gen2 VHDX at $TemplateVhdx..."
    New-VHD -Path $TemplateVhdx -SizeBytes ([uint64]$TemplateSizeGB * 1GB) -Dynamic | Out-Null
    $vhdDisk = Mount-VHD -Path $TemplateVhdx -Passthru | Get-Disk
    $diskNum = $vhdDisk.Number

    Initialize-Disk -Number $diskNum -PartitionStyle GPT | Out-Null
    $efiPart = New-Partition -DiskNumber $diskNum -Size 260MB -GptType '{c12a7328-f81f-11d2-ba4b-00a0c93ec93b}' -AssignDriveLetter
    Format-Volume -Partition $efiPart -FileSystem FAT32 -NewFileSystemLabel 'SYSTEM' -Confirm:$false | Out-Null
    $efiLetter = $efiPart.DriveLetter

    $osPart = New-Partition -DiskNumber $diskNum -UseMaximumSize -AssignDriveLetter
    Format-Volume -Partition $osPart -FileSystem NTFS -NewFileSystemLabel 'Windows' -Confirm:$false | Out-Null
    $osLetter = $osPart.DriveLetter
    Write-SetupLog "Partitions formatted: EFI=${efiLetter}: OS=${osLetter}:"

    Write-SetupLog "Applying Windows image (Index $WimIndex) via DISM..."
    & dism.exe /Apply-Image "/ImageFile:$wimPath" "/Index:$WimIndex" "/ApplyDir:${osLetter}:\" /Quiet
    if ($LASTEXITCODE -ne 0) { throw "DISM Apply-Image failed with exit $LASTEXITCODE" }

    Write-SetupLog "Installing UEFI bootloader via bcdboot..."
    & bcdboot.exe "${osLetter}:\Windows" /s "${efiLetter}:" /f UEFI
    if ($LASTEXITCODE -ne 0) { throw "bcdboot failed with exit $LASTEXITCODE" }

    Write-SetupLog "Staging guest binaries, OpenSSH, and bootstrap scripts..."
    New-Item -ItemType Directory -Force -Path "${osLetter}:\rc\bin", "${osLetter}:\rc\bootstrap", "${osLetter}:\rc\logs", "${osLetter}:\home\$GuestUser\.rc\processes", "${osLetter}:\run\rc", "${osLetter}:\Windows\Panther" | Out-Null
    Copy-Item (Join-Path $InstallDir 'rc-kube.exe') "${osLetter}:\rc\bin\rc-kube.exe" -Force
    Copy-Item (Join-Path $InstallDir 'rc-vm-exec.exe') "${osLetter}:\rc\bin\rc-vm-exec.exe" -Force
    Copy-Item $OpenSshZip "${osLetter}:\rc\bootstrap\OpenSSH-Win64.zip" -Force
    Copy-Item $SshPubKeyPath "${osLetter}:\rc\bootstrap\authorized_keys" -Force
    if (Test-Path $VcRedistExe) {
      Write-SetupLog "Staging offline VC++ Redistributable installer ($VcRedistExe)..."
      Copy-Item $VcRedistExe "${osLetter}:\rc\bootstrap\vc_redist.x64.exe" -Force
    }

    # Pre-provision VC++ 2015-2022 x64 runtime DLLs from host System32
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
    $copiedVc = @()
    foreach ($dll in $vcDlls) {
      $srcDll = Join-Path 'C:\Windows\System32' $dll
      if (Test-Path $srcDll) {
        Copy-Item $srcDll "${osLetter}:\Windows\System32\$dll" -Force
        $copiedVc += $dll
      }
    }
    Write-SetupLog "Staged $($copiedVc.Count) VC++ runtime DLLs."

    # Pre-provision host GPU-P HostDriverStore + vendor runtime DLLs
    $partGpus = @(Get-VMHostPartitionableGpu -ErrorAction SilentlyContinue)
    $selectedGpu = $partGpus | Where-Object { $_.Name -like '*VEN_10DE*' } | Select-Object -First 1
    if (-not $selectedGpu) { $selectedGpu = $partGpus | Select-Object -First 1 }
    if ($selectedGpu) {
      Write-SetupLog "Detected host partitionable GPU: $($selectedGpu.Name)"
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
          New-Item -ItemType Directory -Force -Path $destRepo | Out-Null
          Write-SetupLog "Copying host DriverStore ($drvFolder) -> HostDriverStore..."
          & robocopy.exe $drvSrc $destRepo /E /NFL /NDL /NJH /NJS /NC /NS /NP | Out-Null
          if ($LASTEXITCODE -ge 8) { throw "robocopy HostDriverStore ($drvFolder) failed with exit $LASTEXITCODE" }
          $global:LASTEXITCODE = 0
        }
      }
      if ($selectedGpu.Name -like '*VEN_10DE*') {
        Copy-Item 'C:\Windows\System32\nv*.dll' "${osLetter}:\Windows\System32\" -Force -ErrorAction SilentlyContinue
      }
      Write-SetupLog "Host GPU-P driver pre-provisioning complete."
    } else {
      Write-SetupLog "No partitionable GPU detected on host; skipping HostDriverStore injection."
    }

    $dnsServersExpr = if ($FallbackDns) { "@(`$dns, '$FallbackDns')" } else { "@(`$dns)" }
    $rcVmNetPs1 = @"
`$ErrorActionPreference = 'Continue'
New-Item -ItemType Directory -Force -Path 'C:\rc\logs' | Out-Null
`$log = 'C:\rc\logs\rc-vm-net.log'
function WLog(`$m) { Add-Content -Path `$log -Value ("`$(Get-Date -Format 's') `$m") }

WLog "=== rc-vm-net starting ==="
`$ip = `$null; `$gw = '$GatewayIP'; `$dns = '$DnsIP'
`$dataDiskFlag = `$null; `$dataMount = 'C:\home\$GuestUser'
for (`$i = 0; `$i -lt 15; `$i++) {
  `$kvp = Get-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Virtual Machine\External' -ErrorAction SilentlyContinue
  if (`$kvp -and `$kvp.RC_VM_IP) {
    `$ip = `$kvp.RC_VM_IP
    if (`$kvp.RC_VM_GATEWAY) { `$gw = `$kvp.RC_VM_GATEWAY }
    if (`$kvp.RC_VM_DNS) { `$dns = `$kvp.RC_VM_DNS }
    if (`$null -ne `$kvp.RC_VM_DATA_DISK) { `$dataDiskFlag = "`$(`$kvp.RC_VM_DATA_DISK)" }
    if (`$kvp.RC_VM_DATA_MOUNT) { `$dataMount = `$kvp.RC_VM_DATA_MOUNT }
    break
  }
  Start-Sleep -Seconds 1
}

# Mount optional persistent secondary data VHDX before bringing up static IP / SSH
# so C:\home\$GuestUser is ready before rc-kube.exe serve starts.
try {
  `$dataDisk = `$null
  if (`$dataDiskFlag -eq '1') {
    for (`$i = 0; `$i -lt 15; `$i++) {
      `$dataDisk = Get-Disk | Where-Object { `$_.Number -gt 0 -and -not `$_.IsBoot -and -not `$_.IsSystem } | Sort-Object Number | Select-Object -First 1
      if (`$dataDisk) { break }
      Start-Sleep -Seconds 1
    }
    if (-not `$dataDisk) {
      WLog "WARNING: RC_VM_DATA_DISK=1 set in KVP but no secondary disk was detected"
    }
  } elseif (`$dataDiskFlag -ne '0') {
    `$dataDisk = Get-Disk | Where-Object { `$_.Number -gt 0 -and -not `$_.IsBoot -and -not `$_.IsSystem } | Sort-Object Number | Select-Object -First 1
  }

  if (`$dataDisk) {
    if (`$dataDisk.IsOffline) {
      Set-Disk -Number `$dataDisk.Number -IsOffline `$false -ErrorAction Stop
    }
    if (`$dataDisk.IsReadOnly) {
      Set-Disk -Number `$dataDisk.Number -IsReadOnly `$false -ErrorAction Stop
    }
    `$dataDisk = Get-Disk -Number `$dataDisk.Number -ErrorAction Stop

    `$dataPart = `$null
    `$freshFormat = `$false
    if (`$dataDisk.PartitionStyle -eq 'RAW') {
      WLog "Initializing RAW data disk #`$(`$dataDisk.Number) as GPT + NTFS"
      Initialize-Disk -Number `$dataDisk.Number -PartitionStyle GPT -ErrorAction Stop | Out-Null
      `$dataPart = New-Partition -DiskNumber `$dataDisk.Number -UseMaximumSize -ErrorAction Stop
      Format-Volume -Partition `$dataPart -FileSystem NTFS -NewFileSystemLabel 'rc-data' -Confirm:`$false -ErrorAction Stop | Out-Null
      `$dataPart = Get-Partition -DiskNumber `$dataDisk.Number -PartitionNumber `$dataPart.PartitionNumber -ErrorAction Stop
      `$freshFormat = `$true
    } else {
      WLog "Reusing existing data disk #`$(`$dataDisk.Number) (PartitionStyle=`$(`$dataDisk.PartitionStyle)); skipping format"
      `$dataPart = Get-Partition -DiskNumber `$dataDisk.Number -ErrorAction SilentlyContinue | Where-Object { `$_.Type -eq 'Basic' } | Sort-Object Size -Descending | Select-Object -First 1
      if (-not `$dataPart) {
        `$dataPart = Get-Partition -DiskNumber `$dataDisk.Number -ErrorAction SilentlyContinue | Where-Object { `$_.Type -ne 'Reserved' -and `$_.Size -gt 0 } | Sort-Object Size -Descending | Select-Object -First 1
      }
    }

    if (`$dataPart) {
      `$normalizedMount = `$dataMount.TrimEnd('\') + '\'
      `$hasAccessPath = @(`$dataPart.AccessPaths | Where-Object { `$_ -ieq `$normalizedMount -or `$_ -ieq `$dataMount }).Count -gt 0
      if (-not `$hasAccessPath) {
        if (Test-Path `$dataMount) {
          `$item = Get-Item -Path `$dataMount -Force
          if (`$item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
            [IO.Directory]::Delete(`$dataMount, `$false)
          } else {
            Get-ChildItem -Path `$dataMount -Force -ErrorAction SilentlyContinue | Remove-Item -Recurse -Force -ErrorAction SilentlyContinue
          }
        }
        New-Item -ItemType Directory -Force -Path `$dataMount | Out-Null
        `$dataPart | Add-PartitionAccessPath -AccessPath `$dataMount -ErrorAction Stop
        WLog "Mounted data disk #`$(`$dataDisk.Number) partition #`$(`$dataPart.PartitionNumber) -> `$dataMount"
      } else {
        WLog "Data disk #`$(`$dataDisk.Number) already mounted at `$dataMount"
      }
      New-Item -ItemType Directory -Force -Path (Join-Path `$dataMount '.rc\processes') | Out-Null
      if (`$freshFormat) {
        & icacls.exe `$dataMount /grant "${GuestUser}:(OI)(CI)F" *>> `$log
      }
    } else {
      WLog "WARNING: Data disk #`$(`$dataDisk.Number) has no usable partition; skipping mount"
    }
  }
} catch {
  WLog "ERROR configuring data disk: `$(`$_.Exception.Message)"
}

if (-not `$ip) {
  WLog "WARNING: No KVP RC_VM_IP found; keeping adapter configuration unchanged"
} else {
  WLog "Configuring static IP=`$ip/24 GW=`$gw DNS=`$dns"
  `$adapter = `$null
  for (`$i = 0; `$i -lt 20; `$i++) {
    `$adapter = Get-NetAdapter | Where-Object { `$_.Status -eq 'Up' -and `$_.InterfaceDescription -notmatch 'Loopback' } | Select-Object -First 1
    if (`$adapter) { break }
    Start-Sleep -Seconds 1
  }
  if (`$adapter) {
    `$idx = `$adapter.ifIndex
    Set-NetIPInterface -InterfaceIndex `$idx -Dhcp Disabled -ErrorAction SilentlyContinue
    Get-NetIPAddress -InterfaceIndex `$idx -AddressFamily IPv4 -ErrorAction SilentlyContinue | Remove-NetIPAddress -Confirm:`$false -ErrorAction SilentlyContinue
    Get-NetRoute -InterfaceIndex `$idx -AddressFamily IPv4 -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue | Remove-NetRoute -Confirm:`$false -ErrorAction SilentlyContinue
    New-NetIPAddress -InterfaceIndex `$idx -IPAddress `$ip -PrefixLength 24 -DefaultGateway `$gw -ErrorAction SilentlyContinue | Out-Null
    Set-DnsClientServerAddress -InterfaceIndex `$idx -ServerAddresses $dnsServersExpr -ErrorAction SilentlyContinue
    WLog "Configured adapter `$(`$adapter.Name) (ifIndex=`$idx) -> `$ip"
  }
}

Start-Service sshd -ErrorAction SilentlyContinue
WLog "=== rc-vm-net finished ==="
"@
    Set-Content -Path "${osLetter}:\rc\bootstrap\rc-vm-net.ps1" -Value $rcVmNetPs1 -Encoding UTF8

    $escapedGuestPass = $GuestPassword.Replace("'", "''")
    $firstBootPs1 = @"
`$ErrorActionPreference = 'Continue'
New-Item -ItemType Directory -Force -Path 'C:\rc\logs', 'C:\home\$GuestUser\.rc\processes', 'C:\run\rc' | Out-Null
`$log = 'C:\rc\logs\firstboot.log'
function WLog(`$m) { Add-Content -Path `$log -Value ("`$(Get-Date -Format 's') `$m") }

WLog "=== firstboot starting ==="
`$curPath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if (`$curPath -notlike '*C:\rc\bin*') {
  [Environment]::SetEnvironmentVariable('Path', "`$curPath;C:\rc\bin", 'Machine')
}

`$sshDest = 'C:\Program Files\OpenSSH'
New-Item -ItemType Directory -Force -Path `$sshDest | Out-Null
Expand-Archive -Path 'C:\rc\bootstrap\OpenSSH-Win64.zip' -DestinationPath 'C:\rc\bootstrap\ssh-extract' -Force
`$inner = Get-ChildItem 'C:\rc\bootstrap\ssh-extract' -Directory | Select-Object -First 1
if (`$inner) {
  Copy-Item "`$(`$inner.FullName)\*" `$sshDest -Recurse -Force
} else {
  Copy-Item 'C:\rc\bootstrap\ssh-extract\*' `$sshDest -Recurse -Force
}
& powershell.exe -NoProfile -ExecutionPolicy Bypass -File "`$sshDest\install-sshd.ps1" *>> `$log
Set-Service -Name sshd -StartupType Automatic
New-Item -ItemType Directory -Force -Path 'C:\ProgramData\ssh', 'C:\Users\$GuestUser\.ssh' | Out-Null
Copy-Item 'C:\rc\bootstrap\authorized_keys' 'C:\ProgramData\ssh\administrators_authorized_keys' -Force
Copy-Item 'C:\rc\bootstrap\authorized_keys' 'C:\Users\$GuestUser\.ssh\authorized_keys' -Force
& icacls.exe 'C:\ProgramData\ssh\administrators_authorized_keys' /inheritance:r /grant "Administrators:F" /grant "SYSTEM:F" *>> `$log
& icacls.exe 'C:\Users\$GuestUser\.ssh\authorized_keys' /inheritance:r /grant "${GuestUser}:F" /grant "Administrators:F" /grant "SYSTEM:F" *>> `$log

`$sshdCfg = 'C:\ProgramData\ssh\sshd_config'
if (-not (Test-Path `$sshdCfg)) { Copy-Item "`$sshDest\sshd_config_default" `$sshdCfg -Force }
`$cfgText = Get-Content `$sshdCfg -Raw
`$cfgText = `$cfgText -replace '#PubkeyAuthentication yes', 'PubkeyAuthentication yes'
Set-Content -Path `$sshdCfg -Value `$cfgText -Encoding ASCII

Set-NetFirewallProfile -Profile Domain,Public,Private -Enabled False -ErrorAction SilentlyContinue
& powercfg.exe /change standby-timeout-ac 0
& powercfg.exe /change monitor-timeout-ac 0
& powercfg.exe /hibernate off
New-Item -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\Personalization' -Force | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\Personalization' -Name 'NoLockScreen' -Type DWord -Value 1

# Suppress Defender scans on test paths, SmartScreen prompts, and Toast/first-run popups
try {
  Add-MpPreference -ExclusionPath @('C:\rc', 'C:\home', 'C:\Users\$GuestUser', 'C:\Windows\Temp', 'C:\ProgramData\hyperv-vk') -ErrorAction SilentlyContinue
} catch {}
New-Item -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\System' -Force | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\System' -Name 'EnableSmartScreen' -Type DWord -Value 0
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer' -Name 'SmartScreenEnabled' -Value 'Off' -ErrorAction SilentlyContinue
New-Item -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\Explorer' -Force | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\Explorer' -Name 'DisableNotificationCenter' -Type DWord -Value 1
New-Item -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\CurrentVersion\PushNotifications' -Force | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\CurrentVersion\PushNotifications' -Name 'NoToastApplicationNotification' -Type DWord -Value 1
New-Item -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\CloudContent' -Force | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\CloudContent' -Name 'DisableWindowsConsumerFeatures' -Type DWord -Value 1
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\CloudContent' -Name 'DisableSoftLanding' -Type DWord -Value 1
New-Item -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\OOBE' -Force | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\OOBE' -Name 'DisablePrivacyExperience' -Type DWord -Value 1

`$wl = 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon'
Set-ItemProperty -Path `$wl -Name 'AutoAdminLogon' -Value '1'
Set-ItemProperty -Path `$wl -Name 'DefaultUserName' -Value '$GuestUser'
Set-ItemProperty -Path `$wl -Name 'DefaultPassword' -Value '$escapedGuestPass'

`$action = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument '-NoProfile -ExecutionPolicy Bypass -File C:\rc\bootstrap\rc-vm-net.ps1'
`$trigger = New-ScheduledTaskTrigger -AtStartup
`$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
Register-ScheduledTask -TaskName 'rc-vm-init' -Action `$action -Trigger `$trigger -Principal `$principal -Force *>> `$log

if (Test-Path 'C:\rc\bootstrap\vc_redist.x64.exe') {
  WLog "Installing staged vc_redist.x64.exe..."
  `$vcProc = Start-Process -FilePath 'C:\rc\bootstrap\vc_redist.x64.exe' -ArgumentList '/install','/quiet','/norestart' -Wait -PassThru
  WLog "vc_redist.x64.exe exit code=`$(`$vcProc.ExitCode)"
}

Set-ItemProperty -Path 'HKLM:\System\CurrentControlSet\Control\Terminal Server' -Name 'fDenyTSConnections' -Value 0 -ErrorAction SilentlyContinue
Start-Service sshd -ErrorAction SilentlyContinue
WLog "=== firstboot complete; shutting down to seal template ==="
Set-Content -Path 'C:\rc\bootstrap\template-ready.txt' -Value (Get-Date -Format 'o')
& shutdown.exe /s /t 4 /f
"@
    Set-Content -Path "${osLetter}:\rc\bootstrap\firstboot.ps1" -Value $firstBootPs1 -Encoding UTF8

    $xmlGuestPass = [System.Security.SecurityElement]::Escape($GuestPassword)
    $unattendXml = @"
<?xml version="1.0" encoding="utf-8"?>
<unattend xmlns="urn:schemas-microsoft-com:unattend">
  <settings pass="specialize">
    <component name="Microsoft-Windows-Shell-Setup" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS">
      <ComputerName>win-rc-vm</ComputerName>
      <TimeZone>$TimeZone</TimeZone>
    </component>
    <component name="Microsoft-Windows-Deployment" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS">
      <RunSynchronous>
        <RunSynchronousCommand wcm:action="add" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
          <Order>1</Order>
          <Path>reg add HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\OOBE /v BypassNRO /t REG_DWORD /d 1 /f</Path>
        </RunSynchronousCommand>
        <RunSynchronousCommand wcm:action="add" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
          <Order>2</Order>
          <Path>reg add HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System /v EnableLUA /t REG_DWORD /d 0 /f</Path>
        </RunSynchronousCommand>
      </RunSynchronous>
    </component>
  </settings>
  <settings pass="oobeSystem">
    <component name="Microsoft-Windows-International-Core" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS">
      <InputLocale>en-US</InputLocale>
      <SystemLocale>en-US</SystemLocale>
      <UILanguage>en-US</UILanguage>
      <UserLocale>en-US</UserLocale>
    </component>
    <component name="Microsoft-Windows-Shell-Setup" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS">
      <OOBE>
        <HideEULAPage>true</HideEULAPage>
        <HideLocalAccountScreen>true</HideLocalAccountScreen>
        <HideOEMRegistrationScreen>true</HideOEMRegistrationScreen>
        <HideOnlineAccountScreens>true</HideOnlineAccountScreens>
        <HideWirelessSetupInOOBE>true</HideWirelessSetupInOOBE>
        <NetworkLocation>Work</NetworkLocation>
        <ProtectYourPC>3</ProtectYourPC>
        <SkipMachineOOBE>true</SkipMachineOOBE>
        <SkipUserOOBE>true</SkipUserOOBE>
      </OOBE>
      <UserAccounts>
        <LocalAccounts>
          <LocalAccount wcm:action="add" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
            <Name>$GuestUser</Name>
            <DisplayName>$GuestUser</DisplayName>
            <Group>Administrators</Group>
            <Password>
              <Value>$xmlGuestPass</Value>
              <PlainText>true</PlainText>
            </Password>
          </LocalAccount>
        </LocalAccounts>
      </UserAccounts>
      <AutoLogon>
        <Enabled>true</Enabled>
        <Username>$GuestUser</Username>
        <LogonCount>999999</LogonCount>
        <Password>
          <Value>$xmlGuestPass</Value>
          <PlainText>true</PlainText>
        </Password>
      </AutoLogon>
      <FirstLogonCommands>
        <SynchronousCommand wcm:action="add" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
          <Order>1</Order>
          <CommandLine>powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\rc\bootstrap\firstboot.ps1</CommandLine>
          <Description>Install OpenSSH and seal Windows template</Description>
        </SynchronousCommand>
      </FirstLogonCommands>
    </component>
  </settings>
</unattend>
"@
    Set-Content -Path "${osLetter}:\Windows\Panther\Unattend.xml" -Value $unattendXml -Encoding UTF8
  } finally {
    Dismount-VHD -Path $TemplateVhdx -ErrorAction SilentlyContinue
    Dismount-DiskImage -ImagePath $IsoPath -ErrorAction SilentlyContinue
  }

  Write-SetupLog "Booting temporary VM $prepVmName to complete unattended OOBE + firstboot..."
  New-VM -Name $prepVmName -Generation 2 -MemoryStartupBytes 4GB -VHDPath $TemplateVhdx -SwitchName $VSwitch | Out-Null
  Set-VM -Name $prepVmName -ProcessorCount 4 -DynamicMemory -MemoryMinimumBytes 2GB -MemoryMaximumBytes 6GB -AutomaticCheckpointsEnabled $false -CheckpointType Disabled -AutomaticStopAction TurnOff | Out-Null
  Set-VMFirmware -VMName $prepVmName -EnableSecureBoot Off | Out-Null
  Start-VM -Name $prepVmName

  $deadline = (Get-Date).AddMinutes(10)
  $sealed = $false
  Start-Sleep -Seconds 25
  while ((Get-Date) -lt $deadline) {
    $vm = Get-VM -Name $prepVmName
    if ($vm.State -eq 'Off') {
      $sealed = $true
      break
    }
    Write-SetupLog "  prep VM state=$($vm.State) uptime=$($vm.Uptime)"
    Start-Sleep -Seconds 15
  }
  if (-not $sealed) { throw "Timed out waiting for $prepVmName to finish OOBE and shut down" }

  Remove-VM -Name $prepVmName -Force

  if (-not $SkipVerificationTools) {
    $enrichScript = Join-Path $PSScriptRoot 'enrich-template-vhdx.ps1'
    if (-not (Test-Path $enrichScript)) {
      $enrichScript = Join-Path $InstallDir 'scripts\enrich-template-vhdx.ps1'
    }
    if (-not (Test-Path $enrichScript)) {
      throw "Missing enrich-template-vhdx.ps1 (expected next to setup-hyperv-vk.ps1 or under $InstallDir\scripts). Pass -SkipVerificationTools to build a minimal base VHDX."
    }
    Write-SetupLog "Injecting verification tools and offline popup-free sandbox policies via $enrichScript..."
    $enrichParams = @{
      TemplateVhdx  = $TemplateVhdx
      GuestUser     = $GuestUser
      ToolsCacheDir = $ToolsCacheDir
      InPlace       = $true
      LogFile       = $logFile
    }
    if ($FfmpegSource) { $enrichParams.FfmpegSource = $FfmpegSource }
    if ($NodeSource)   { $enrichParams.NodeSource   = $NodeSource }
    if ($PwshSource)   { $enrichParams.PwshSource   = $PwshSource }
    if ($AuvSource)    { $enrichParams.AuvSource    = $AuvSource }
    & $enrichScript @enrichParams
  }

  Set-ItemProperty -Path $TemplateVhdx -Name IsReadOnly -Value $true
  Set-Content -Path $templateDoneMarker -Value (Get-Date -Format 'o')
  Write-SetupLog "TEMPLATE_SEALED_OK: $TemplateVhdx"
} else {
  Write-SetupLog "Template already sealed at $TemplateVhdx, skipping build (use -ForceRebuildTemplate to rebuild)."
}

if ($SkipServiceInstall) {
  Write-SetupLog "Skipping WinSW service installation (-SkipServiceInstall)."
  exit 0
}

Write-SetupLog "Installing $ServiceName Windows service via WinSW..."
if (-not (Test-Path $WinSwExe)) { throw "Missing WinSW executable: $WinSwExe" }
$svcExe = Join-Path $InstallDir "$ServiceName-svc.exe"
$svcXml = Join-Path $InstallDir "$ServiceName-svc.xml"

if (Get-Service -Name $ServiceName -ErrorAction SilentlyContinue) {
  Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
  if (Test-Path $svcExe) { & $svcExe uninstall 2>$null | Out-Null }
  Start-Sleep -Seconds 2
}

Copy-Item $WinSwExe $svcExe -Force
$tpmFlag = if ($EnableTpm) { ' --enable-tpm' } else { '' }
$xmlContent = @"
<service>
  <id>$ServiceName</id>
  <name>Windows Hyper-V Virtual Kubelet</name>
  <description>Virtual Kubelet provider scheduling Windows Hyper-V VMs for Kubernetes Workspaces</description>
  <executable>$InstallDir\hyperv-vk.exe</executable>
  <arguments>--nodename $NodeName --node-ip $NodeIP --port $ListenPort --kubeconfig $InstallDir\kubeconfig.yaml --cert $InstallDir\pki\kubelet.crt --key $InstallDir\pki\kubelet.key --ca $InstallDir\pki\ca.crt --client-auth $ClientAuth --kubelet-auth $KubeletAuth --template-vhdx $TemplateVhdx --pods-dir $PodsDir --data-disks-dir $DataDisksDir --data-disk-mode $DataDiskMode --default-data-disk-gb $DefaultDataDiskGB --vswitch $VSwitch --subnet-prefix $SubnetPrefix --gateway-ip $GatewayIP --dns-ip $DnsIP --ssh-key $SshPrivateKeyPath --ssh-user $GuestUser --gpu-partition $GpuPartition --gpu-low-mmio-gb $GpuLowMmioGB --gpu-high-mmio-gb $GpuHighMmioGB --sync-gpu-drivers$tpmFlag</arguments>
  <logpath>$InstallDir\logs</logpath>
  <log mode="roll-by-size"><sizeThreshold>10240</sizeThreshold><keepFiles>3</keepFiles></log>
  <onfailure action="restart" delay="5 sec" />
</service>
"@
New-Item -ItemType Directory -Force -Path "$InstallDir\logs" | Out-Null
Set-Content -Path $svcXml -Value $xmlContent -Encoding UTF8

$fwRuleName = "$ServiceName-$ListenPort"
if (-not (Get-NetFirewallRule -DisplayName $fwRuleName -ErrorAction SilentlyContinue)) {
  New-NetFirewallRule -DisplayName $fwRuleName -Direction Inbound -Protocol TCP -LocalPort $ListenPort -Action Allow | Out-Null
}

& $svcExe install
if ($LASTEXITCODE -ne 0) { throw "WinSW install failed (exit $LASTEXITCODE)" }
& $svcExe start
if ($LASTEXITCODE -ne 0) { throw "WinSW start failed (exit $LASTEXITCODE)" }

Start-Sleep -Seconds 3
$svc = Get-Service -Name $ServiceName
Write-SetupLog "SERVICE_STATUS: $($svc.Name) = $($svc.Status)"
Write-SetupLog "=== ALL_DONE_OK ==="
