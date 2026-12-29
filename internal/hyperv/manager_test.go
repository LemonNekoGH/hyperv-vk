package hyperv

import (
	"context"
	"strings"
	"testing"
)

func TestBuildStartVMScript(t *testing.T) {
	spec := VMSpec{
		VMName:       "rc-pod-rc-dev-win-desktop",
		VHDXPath:     `C:\ProgramData\hyperv-vk\pods\rc-dev-win-desktop.vhdx`,
		TemplateVHDX: `C:\ProgramData\hyperv-vk\templates\win11-base.vhdx`,
		VSwitch:      "hyperv-vk-vswitch",
		IP:           "10.240.0.50",
		GatewayIP:    "10.240.0.1",
		DNSServerIP:  "10.240.0.2",
		Hostname:     "win-desktop",
		VCPUs:        4,
		MemoryGB:     4,
		MinMemoryGB:  2,
		MaxMemoryGB:  6,
		GPU: GPUConfig{
			Mode:        "auto",
			LowMMIOGB:   3,
			HighMMIOGB:  32,
			SyncDrivers: true,
		},
	}

	script := BuildStartVMScript(spec)

	required := []string{
		"$gpuMode = 'auto'",
		"$gpuLowMmioGB = 3",
		"$gpuHighMmioGB = 32",
		"$syncGpuDrivers = $true",
		"Get-VMHostPartitionableGpu",
		"Add-VMGpuPartitionAdapter",
		"-GuestControlledCacheTypes $true",
		"-LowMemoryMappedIoSpace ([uint64]$gpuLowMmioGB * 1GB)",
		"-HighMemoryMappedIoSpace ([uint64]$gpuHighMmioGB * 1GB)",
		"-AutomaticStopAction TurnOff",
		"HostDriverStore\\FileRepository",
		"vcruntime140.dll",
		"vcruntime140_1.dll",
		"msvcp140.dll",
		"RC_VM_IP",
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("start VM script missing expected snippet %q", want)
		}
	}
	if !strings.Contains(script, "$enableTpm = $false") {
		t.Errorf("expected vTPM disabled by default in start VM script")
	}
	if !strings.Contains(script, "$dataDiskEnabled = $false") {
		t.Errorf("expected data disk disabled by default in start VM script")
	}
}

func TestBuildStartVMScriptWithTPM(t *testing.T) {
	spec := VMSpec{
		VMName:       "rc-pod-rc-dev-win-desktop",
		VHDXPath:     `C:\ProgramData\hyperv-vk\pods\rc-dev-win-desktop.vhdx`,
		TemplateVHDX: `C:\ProgramData\hyperv-vk\templates\win11-base.vhdx`,
		VSwitch:      "hyperv-vk-vswitch",
		IP:           "10.240.0.50",
		GatewayIP:    "10.240.0.1",
		DNSServerIP:  "10.240.0.2",
		Hostname:     "win-desktop",
		VCPUs:        4,
		MemoryGB:     4,
		MinMemoryGB:  2,
		MaxMemoryGB:  6,
		EnableTPM:    true,
	}

	script := BuildStartVMScript(spec)

	required := []string{
		"$enableTpm = $true",
		"$vmSec = Get-VMSecurity -VMName $vmName",
		"if (-not $vmSec.TpmEnabled)",
		"Set-VMKeyProtector -VMName $vmName -NewLocalKeyProtector",
		"Enable-VMTPM -VMName $vmName",
		`Write-Host "VTPM_ENABLED $vmName"`,
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("start VM script with TPM missing expected snippet %q", want)
		}
	}
}

func TestBuildStartVMScriptWithDataDisk(t *testing.T) {
	spec := VMSpec{
		VMName:       "rc-pod-rc-dev-win-desktop",
		VHDXPath:     `C:\ProgramData\hyperv-vk\pods\rc-dev-win-desktop.vhdx`,
		TemplateVHDX: `C:\ProgramData\hyperv-vk\templates\win11-base.vhdx`,
		VSwitch:      "hyperv-vk-vswitch",
		IP:           "10.240.0.50",
		GatewayIP:    "10.240.0.1",
		DNSServerIP:  "10.240.0.2",
		Hostname:     "win-desktop",
		VCPUs:        4,
		MemoryGB:     4,
		MinMemoryGB:  2,
		MaxMemoryGB:  6,
		DataDisk: DataDiskConfig{
			Enabled:   true,
			Path:      `C:\ProgramData\hyperv-vk\data\rc-dev-win-desktop.vhdx`,
			SizeGB:    40,
			MountPath: `C:\home\agent`,
		},
	}

	script := BuildStartVMScript(spec)

	required := []string{
		"$dataDiskEnabled = $true",
		`$dataVhdx = 'C:\ProgramData\hyperv-vk\data\rc-dev-win-desktop.vhdx'`,
		"$dataDiskSizeBytes = [uint64]40 * 1GB",
		`$dataMountPath = 'C:\home\agent'`,
		"New-VHD -Path $dataVhdx -SizeBytes $dataDiskSizeBytes -Dynamic",
		"Add-VMHardDiskDrive -VMName $vmName -ControllerType SCSI -Path $dataVhdx",
		"'RC_VM_DATA_DISK'",
		"'RC_VM_DATA_MOUNT'",
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("start VM script with data disk missing expected snippet %q", want)
		}
	}
}

func TestBuildDeleteVMScriptPreservesSecondaryDisks(t *testing.T) {
	osVhdx := `C:\ProgramData\hyperv-vk\pods\rc-dev-win-desktop.vhdx`
	script := BuildDeleteVMScript("rc-pod-rc-dev-win-desktop", osVhdx)

	required := []string{
		"Stop-VM -Name $vmName -TurnOff -Force",
		"Get-VMHardDiskDrive -VMName $vmName -ErrorAction SilentlyContinue | Where-Object { $_.Path -ne $vhdx } | Remove-VMHardDiskDrive -ErrorAction SilentlyContinue",
		"Remove-VM -Name $vmName -Force",
		"Remove-Item -Path $vhdx -Force",
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("delete VM script missing expected snippet %q", want)
		}
	}
	if strings.Contains(script, "dataVhdx") {
		t.Errorf("delete VM script must never reference or delete dataVhdx")
	}
}

func TestParseVMListOutput(t *testing.T) {
	t.Run("empty output", func(t *testing.T) {
		vms, err := ParseVMListOutput("[]\r\n")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vms) != 0 {
			t.Fatalf("expected 0 vms, got %d", len(vms))
		}
	})

	t.Run("single powershell object", func(t *testing.T) {
		vms, err := ParseVMListOutput(`{"Name":"rc-pod-dev-a","State":"Running"}`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vms) != 1 || vms[0].Name != "rc-pod-dev-a" || vms[0].State != "Running" {
			t.Fatalf("unexpected vms: %+v", vms)
		}
	})

	t.Run("array of objects", func(t *testing.T) {
		vms, err := ParseVMListOutput(`[{"Name":"rc-pod-dev-a","State":"Running"},{"Name":"rc-pod-dev-b","State":"Off"}]`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vms) != 2 || vms[1].State != "Off" {
			t.Fatalf("unexpected vms: %+v", vms)
		}
	})
}

func TestManagerListManaged(t *testing.T) {
	var captured string
	mgr := NewManager(func(ctx context.Context, script string) (string, error) {
		captured = script
		return `{"Name":"rc-pod-default-demo","State":"Running"}`, nil
	})
	vms, err := mgr.ListManaged(context.Background(), "rc-pod-")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(captured, "Get-VM -Name 'rc-pod-*'") {
		t.Fatalf("unexpected script: %s", captured)
	}
	if len(vms) != 1 || vms[0].Name != "rc-pod-default-demo" {
		t.Fatalf("unexpected result: %+v", vms)
	}
}
