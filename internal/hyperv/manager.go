package hyperv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"strings"
)

// GPUConfig controls Hyper-V GPU Partitioning (GPU-P) for a VM.
type GPUConfig struct {
	Mode         string
	InstancePath string
	LowMMIOGB    int
	HighMMIOGB   int
	SyncDrivers  bool
}

// DataDiskConfig controls an optional persistent secondary data VHDX attached to a VM.
type DataDiskConfig struct {
	Enabled   bool
	Path      string
	SizeGB    int
	MountPath string
}

// VMSpec describes the Hyper-V virtual machine to create or start for a Pod.
type VMSpec struct {
	VMName       string
	VHDXPath     string
	TemplateVHDX string
	VSwitch      string
	IP           string
	GatewayIP    string
	DNSServerIP  string
	Hostname     string
	VCPUs        int
	MemoryGB     int
	MinMemoryGB  int
	MaxMemoryGB  int
	EnableTPM    bool
	GPU          GPUConfig
	DataDisk     DataDiskConfig
}

// VMInfo summarizes an existing Hyper-V VM on the host.
type VMInfo struct {
	Name  string `json:"Name"`
	State string `json:"State"`
}

// ScriptRunner executes a PowerShell script and returns combined stdout/stderr.
type ScriptRunner func(ctx context.Context, script string) (string, error)

// Manager orchestrates Hyper-V VMs on the local Windows host.
type Manager struct {
	run ScriptRunner
}

// NewManager creates a Manager backed by powershell.exe unless a custom runner is provided.
func NewManager(runner ScriptRunner) *Manager {
	if runner == nil {
		runner = runPowerShell
	}
	return &Manager{run: runner}
}

// EnsureAndStart creates a differencing VHDX and Generation 2 VM if absent, configures
// optional GPU-P and KVP network metadata, and ensures the VM is running.
func (m *Manager) EnsureAndStart(ctx context.Context, spec VMSpec) error {
	script := BuildStartVMScript(spec)
	out, err := m.run(ctx, script)
	if err != nil {
		return fmt.Errorf("hyper-v start vm %s: %w (out: %s)", spec.VMName, err, strings.TrimSpace(out))
	}
	log.Printf("[HyperV] %s", strings.TrimSpace(out))
	return nil
}

// Delete powers off and removes the VM along with its differencing VHDX.
func (m *Manager) Delete(ctx context.Context, vmName, vhdxPath string) error {
	script := BuildDeleteVMScript(vmName, vhdxPath)
	out, err := m.run(ctx, script)
	if err != nil {
		log.Printf("[HyperV] delete vm %s warning: %v (%s)", vmName, err, strings.TrimSpace(out))
		return err
	}
	log.Printf("[HyperV] %s", strings.TrimSpace(out))
	return nil
}

// ListManaged lists Hyper-V VMs whose names begin with prefix.
func (m *Manager) ListManaged(ctx context.Context, prefix string) ([]VMInfo, error) {
	script := BuildListVMsScript(prefix)
	out, err := m.run(ctx, script)
	if err != nil {
		return nil, fmt.Errorf("hyper-v list vms (prefix=%q): %w (out: %s)", prefix, err, strings.TrimSpace(out))
	}
	return ParseVMListOutput(out)
}

// BuildStartVMScript renders the PowerShell script that provisions and starts a VM.
func BuildStartVMScript(spec VMSpec) string {
	gpuMode := spec.GPU.Mode
	if gpuMode == "" {
		gpuMode = "auto"
	}
	lowMMIOGB := spec.GPU.LowMMIOGB
	if lowMMIOGB <= 0 {
		lowMMIOGB = 3
	}
	highMMIOGB := spec.GPU.HighMMIOGB
	if highMMIOGB <= 0 {
		highMMIOGB = 32
	}
	minMemGB := spec.MinMemoryGB
	if minMemGB <= 0 {
		minMemGB = 2
	}
	if minMemGB > spec.MemoryGB && spec.MemoryGB > 0 {
		minMemGB = spec.MemoryGB
	}
	enableTPMFlag := "$false"
	if spec.EnableTPM {
		enableTPMFlag = "$true"
	}
	syncDriversFlag := "$false"
	if spec.GPU.SyncDrivers {
		syncDriversFlag = "$true"
	}
	dataDiskEnabledFlag := "$false"
	if spec.DataDisk.Enabled {
		dataDiskEnabledFlag = "$true"
	}
	dataDiskSizeGB := spec.DataDisk.SizeGB
	if dataDiskSizeGB <= 0 {
		dataDiskSizeGB = 20
	}
	dataMountPath := spec.DataDisk.MountPath
	if dataMountPath == "" {
		dataMountPath = `C:\home\agent`
	}

	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$vmName = '%s'
$vhdx = '%s'
$template = '%s'
$vswitch = '%s'
$ip = '%s'
$gw = '%s'
$dns = '%s'
$hostname = '%s'
$vcpus = %d
$memBytes = [int64]%d * 1GB
$minMemBytes = [int64]%d * 1GB
$maxMemBytes = [int64]%d * 1GB
$enableTpm = %s
$gpuMode = '%s'
$gpuInstancePath = '%s'
$gpuLowMmioGB = %d
$gpuHighMmioGB = %d
$syncGpuDrivers = %s
$dataDiskEnabled = %s
$dataVhdx = '%s'
$dataDiskSizeBytes = [uint64]%d * 1GB
$dataMountPath = '%s'

if (-not (Test-Path $template)) {
  throw "Template VHDX not found: $template"
}

$isNewVM = $false
$vm = Get-VM -Name $vmName -ErrorAction SilentlyContinue
if (-not $vm) {
  $isNewVM = $true
  if (-not (Test-Path $vhdx)) {
    New-VHD -Path $vhdx -ParentPath $template -Differencing | Out-Null
  }
  New-VM -Name $vmName -Generation 2 -MemoryStartupBytes $memBytes -VHDPath $vhdx -SwitchName $vswitch | Out-Null
  Set-VM -Name $vmName -ProcessorCount $vcpus -DynamicMemory -MemoryMinimumBytes $minMemBytes -MemoryMaximumBytes $maxMemBytes -AutomaticCheckpointsEnabled $false -CheckpointType Disabled -AutomaticStopAction TurnOff | Out-Null
  Set-VMFirmware -VMName $vmName -EnableSecureBoot Off | Out-Null
  Enable-VMIntegrationService -VMName $vmName -Name 'Key-Value Pair Exchange','Guest Service Interface','Heartbeat','Shutdown' -ErrorAction SilentlyContinue | Out-Null
}

# Configure Hyper-V virtual TPM 2.0 (vTPM) when enabled (requires local key protector on Gen2 VM)
$vm = Get-VM -Name $vmName
if ($enableTpm -and $vm.State -eq 'Off') {
  $vmSec = Get-VMSecurity -VMName $vmName
  if (-not $vmSec.TpmEnabled) {
    Set-VMKeyProtector -VMName $vmName -NewLocalKeyProtector | Out-Null
    Enable-VMTPM -VMName $vmName | Out-Null
    Write-Host "VTPM_ENABLED $vmName"
  }
}

# Configure Hyper-V GPU-P (partitionable GPU + MMIO apertures + GuestControlledCacheTypes for Write-Combining)
if ($gpuMode -ne 'off' -and $vm.State -eq 'Off') {
  $gpus = @(Get-VMHostPartitionableGpu -ErrorAction SilentlyContinue)
  $selectedGpuPath = ''
  if ($gpuInstancePath) {
    $matched = $gpus | Where-Object { $_.Name -eq $gpuInstancePath } | Select-Object -First 1
    if ($matched) {
      $selectedGpuPath = $matched.Name
    } else {
      $selectedGpuPath = $gpuInstancePath
    }
  } else {
    $preferred = $gpus | Where-Object { $_.Name -like '*VEN_10DE*' } | Select-Object -First 1
    if (-not $preferred) {
      $preferred = $gpus | Select-Object -First 1
    }
    if ($preferred) {
      $selectedGpuPath = $preferred.Name
    }
  }

  if (-not $selectedGpuPath) {
    if ($gpuMode -eq 'on') {
      throw "GPU-P required (mode=on) but no partitionable GPU was found on host"
    }
    Write-Host "GPUP_SKIPPED no partitionable GPU detected"
  } else {
    $existingGpu = Get-VMGpuPartitionAdapter -VMName $vmName -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $existingGpu -or ($gpuInstancePath -and $existingGpu.InstancePath -ne $selectedGpuPath)) {
      Remove-VMGpuPartitionAdapter -VMName $vmName -ErrorAction SilentlyContinue
      Add-VMGpuPartitionAdapter -VMName $vmName -InstancePath $selectedGpuPath
    }
    # GuestControlledCacheTypes=$true enables guest Write-Combining (WC) cache attributes on GPU MMIO apertures.
    Set-VM -Name $vmName -GuestControlledCacheTypes $true -LowMemoryMappedIoSpace ([uint64]$gpuLowMmioGB * 1GB) -HighMemoryMappedIoSpace ([uint64]$gpuHighMmioGB * 1GB) -AutomaticStopAction TurnOff | Out-Null
    try {
      Set-VMGpuPartitionAdapter -VMName $vmName -MinPartitionVRAM 80000000 -MaxPartitionVRAM 100000000 -OptimalPartitionVRAM 100000000 -MinPartitionEncode 80000000 -MaxPartitionEncode 100000000 -OptimalPartitionEncode 100000000 -MinPartitionDecode 80000000 -MaxPartitionDecode 100000000 -OptimalPartitionDecode 100000000 -MinPartitionCompute 80000000 -MaxPartitionCompute 100000000 -OptimalPartitionCompute 100000000 | Out-Null
    } catch {
      Write-Host "GPUP_FRACTIONS_DEFAULT: $($_.Exception.Message)"
    }
    Write-Host "GPUP_ATTACHED $selectedGpuPath LowMMIO=${gpuLowMmioGB}GB HighMMIO=${gpuHighMmioGB}GB"

    # Sync host GPU HostDriverStore, nv*.dll, and VC++ runtime DLLs into fresh differencing VHDX if not already baked in template.
    if ($syncGpuDrivers -and $isNewVM) {
      $driverFolders = New-Object 'System.Collections.Generic.HashSet[string]' ([System.StringComparer]::OrdinalIgnoreCase)
      $venDevMatch = [regex]::Match($selectedGpuPath, 'VEN_[0-9A-Fa-f]{4}&DEV_[0-9A-Fa-f]{4}')
      $controllers = @(Get-CimInstance -ClassName Win32_VideoController -ErrorAction SilentlyContinue)
      $matchedControllers = @()
      if ($venDevMatch.Success) {
        $matchedControllers = @($controllers | Where-Object { $_.PNPDeviceID -like "*$($venDevMatch.Value)*" })
      }
      if ($matchedControllers.Count -eq 0 -and $selectedGpuPath -like '*VEN_10DE*') {
        $matchedControllers = @($controllers | Where-Object { $_.PNPDeviceID -like '*VEN_10DE*' })
      }
      foreach ($ctrl in $matchedControllers) {
        if (-not $ctrl.InstalledDisplayDrivers) { continue }
        foreach ($drvPath in ($ctrl.InstalledDisplayDrivers -split ',')) {
          $m = [regex]::Match($drvPath.Trim(), 'DriverStore\\FileRepository\\([^\\]+)', [System.Text.RegularExpressions.RegexOptions]::IgnoreCase)
          if ($m.Success) {
            $null = $driverFolders.Add($m.Groups[1].Value)
          }
        }
      }

      $disk = Mount-VHD -Path $vhdx -Passthru | Get-Disk
      try {
        $osPart = Get-Partition -DiskNumber $disk.Number | Where-Object { $_.Type -eq 'Basic' -and $_.Size -gt 10GB } | Select-Object -First 1
        if ($osPart) {
          if (-not $osPart.DriveLetter) {
            $osPart | Add-PartitionAccessPath -AssignDriveLetter
            $osPart = Get-Partition -DiskNumber $disk.Number -PartitionNumber $osPart.PartitionNumber
          }
          $letter = $osPart.DriveLetter
          $syncedDrivers = 0
          foreach ($drvFolder in $driverFolders) {
            $drvSrc = Join-Path 'C:\Windows\System32\DriverStore\FileRepository' $drvFolder
            $destRepo = "${letter}:\Windows\System32\HostDriverStore\FileRepository\$drvFolder"
            if ((Test-Path $drvSrc) -and (-not (Test-Path $destRepo))) {
              New-Item -ItemType Directory -Force -Path $destRepo | Out-Null
              & robocopy.exe $drvSrc $destRepo /E /NFL /NDL /NJH /NJS /NC /NS /NP | Out-Null
              if ($LASTEXITCODE -ge 8) {
                throw "robocopy HostDriverStore ($drvFolder) failed with exit code $LASTEXITCODE"
              }
              $global:LASTEXITCODE = 0
              $syncedDrivers++
            }
          }
          if ($selectedGpuPath -like '*VEN_10DE*') {
            Get-ChildItem 'C:\Windows\System32\nv*.dll' -ErrorAction SilentlyContinue | ForEach-Object {
              $dst = Join-Path "${letter}:\Windows\System32" $_.Name
              if (-not (Test-Path $dst)) {
                Copy-Item $_.FullName $dst -Force -ErrorAction SilentlyContinue
              }
            }
          }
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
          $syncedVc = 0
          foreach ($dll in $vcDlls) {
            $srcDll = Join-Path 'C:\Windows\System32' $dll
            $dstDll = Join-Path "${letter}:\Windows\System32" $dll
            if ((Test-Path $srcDll) -and (-not (Test-Path $dstDll))) {
              Copy-Item $srcDll $dstDll -Force -ErrorAction SilentlyContinue
              $syncedVc++
            }
          }
          Write-Host "GPUP_VHDX_SYNC drivers_copied=$syncedDrivers vc_dlls_copied=$syncedVc"
        }
      } finally {
        Dismount-VHD -Path $vhdx -ErrorAction SilentlyContinue
      }
    }
  }
}

# Attach optional persistent data VHDX (created dynamically on first use, reused across Pod recreations)
if ($dataDiskEnabled) {
  if (-not $dataVhdx) {
    throw "Data disk enabled but data VHDX path is empty"
  }
  $dataDir = Split-Path -Parent $dataVhdx
  if ($dataDir -and (-not (Test-Path $dataDir))) {
    New-Item -ItemType Directory -Force -Path $dataDir | Out-Null
  }
  if (-not (Test-Path $dataVhdx)) {
    New-VHD -Path $dataVhdx -SizeBytes $dataDiskSizeBytes -Dynamic | Out-Null
    Write-Host "DATA_VHDX_CREATED $dataVhdx"
  } else {
    Write-Host "DATA_VHDX_REUSED $dataVhdx"
  }
  $attachedDrives = @(Get-VMHardDiskDrive -VMName $vmName -ErrorAction SilentlyContinue)
  $alreadyAttached = $attachedDrives | Where-Object { $_.Path -eq $dataVhdx } | Select-Object -First 1
  if (-not $alreadyAttached) {
    Add-VMHardDiskDrive -VMName $vmName -ControllerType SCSI -Path $dataVhdx | Out-Null
    Write-Host "DATA_VHDX_ATTACHED $dataVhdx"
  }
}

# Inject KVP metadata (RC_VM_IP, RC_VM_GATEWAY, RC_VM_DNS, RC_VM_HOSTNAME, RC_VM_DATA_DISK)
$vmms = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualSystemManagementService
$vmObj = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "ElementName='$vmName'"
$kvpData = @{
  'RC_VM_IP' = $ip
  'RC_VM_GATEWAY' = $gw
  'RC_VM_DNS' = $dns
  'RC_VM_HOSTNAME' = $hostname
  'RC_VM_DATA_DISK' = $(if ($dataDiskEnabled) { '1' } else { '0' })
}
if ($dataDiskEnabled) {
  $kvpData['RC_VM_DATA_MOUNT'] = $dataMountPath
}
foreach ($k in $kvpData.Keys) {
  $item = New-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_KvpExchangeDataItem -Property @{
    Name = $k
    Data = $kvpData[$k]
    Source = [uint16]0
  } -ClientOnly
  $cimStr = [Microsoft.Management.Infrastructure.Serialization.CimSerializer]::Create().Serialize($item, [Microsoft.Management.Infrastructure.Serialization.InstanceSerializationOptions]::None)
  $xml = [System.Text.Encoding]::Unicode.GetString($cimStr)
  $null = Invoke-CimMethod -InputObject $vmms -MethodName RemoveKvpItems -Arguments @{ TargetSystem = $vmObj; DataItems = @($xml) } -ErrorAction SilentlyContinue
  $res = Invoke-CimMethod -InputObject $vmms -MethodName AddKvpItems -Arguments @{ TargetSystem = $vmObj; DataItems = @($xml) } -ErrorAction SilentlyContinue
}

$vm = Get-VM -Name $vmName
if ($vm.State -ne 'Running') {
  Start-VM -Name $vmName
}
Write-Host "VM_STARTED $vmName IP=$ip"
`,
		EscapePS(spec.VMName),
		EscapePS(spec.VHDXPath),
		EscapePS(spec.TemplateVHDX),
		EscapePS(spec.VSwitch),
		EscapePS(spec.IP),
		EscapePS(spec.GatewayIP),
		EscapePS(spec.DNSServerIP),
		EscapePS(spec.Hostname),
		spec.VCPUs,
		spec.MemoryGB,
		minMemGB,
		spec.MaxMemoryGB,
		enableTPMFlag,
		EscapePS(gpuMode),
		EscapePS(spec.GPU.InstancePath),
		lowMMIOGB,
		highMMIOGB,
		syncDriversFlag,
		dataDiskEnabledFlag,
		EscapePS(spec.DataDisk.Path),
		dataDiskSizeGB,
		EscapePS(dataMountPath),
	)
}

// BuildDeleteVMScript renders the PowerShell script that stops and deletes a VM and
// its ephemeral OS differencing VHDX while detaching and preserving any secondary data VHDX.
func BuildDeleteVMScript(vmName, vhdxPath string) string {
	return fmt.Sprintf(`
$ErrorActionPreference = 'SilentlyContinue'
$vmName = '%s'
$vhdx = '%s'
$vm = Get-VM -Name $vmName -ErrorAction SilentlyContinue
if ($vm) {
  if ($vm.State -ne 'Off') {
    Stop-VM -Name $vmName -TurnOff -Force
  }
  # Detach any secondary/persistent data VHDXs before deleting the VM; never delete them.
  Get-VMHardDiskDrive -VMName $vmName -ErrorAction SilentlyContinue | Where-Object { $_.Path -ne $vhdx } | Remove-VMHardDiskDrive -ErrorAction SilentlyContinue
  Remove-VM -Name $vmName -Force
}
# Only remove the ephemeral per-pod OS differencing VHDX.
if ($vhdx -and (Test-Path $vhdx)) {
  Remove-Item -Path $vhdx -Force
}
Write-Host "VM_DELETED $vmName"
`, EscapePS(vmName), EscapePS(vhdxPath))
}

// BuildListVMsScript renders the PowerShell script that lists managed VMs as JSON.
func BuildListVMsScript(prefix string) string {
	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$vms = @(Get-VM -Name '%s*' -ErrorAction SilentlyContinue | ForEach-Object { [PSCustomObject]@{ Name = $_.Name; State = $_.State.ToString() } })
if ($vms.Count -eq 0) {
  Write-Output '[]'
} else {
  $vms | ConvertTo-Json -Compress
}
`, EscapePS(prefix))
}

// ParseVMListOutput decodes JSON emitted by BuildListVMsScript (handling PowerShell 5.1's
// single-object vs array serialization).
func ParseVMListOutput(out string) ([]VMInfo, error) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []VMInfo
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, fmt.Errorf("decode vm list json: %w", err)
		}
		return list, nil
	}
	var single VMInfo
	if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
		return nil, fmt.Errorf("decode vm json: %w", err)
	}
	return []VMInfo{single}, nil
}

// EscapePS escapes single quotes for single-quoted PowerShell string literals.
func EscapePS(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func runPowerShell(ctx context.Context, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}
