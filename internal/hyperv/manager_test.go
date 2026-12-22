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
			LowMMIOGB:   1,
			HighMMIOGB:  8,
			SyncDrivers: true,
		},
	}

	script := BuildStartVMScript(spec)

	required := []string{
		"$gpuMode = 'auto'",
		"$gpuLowMmioGB = 1",
		"$gpuHighMmioGB = 8",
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
