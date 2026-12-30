package provider

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/LemonNekoGH/hyperv-vk/internal/hyperv"
)

type deletedVMCall struct {
	vmName   string
	vhdxPath string
}

type fakeVMManager struct {
	mu          sync.Mutex
	started     []hyperv.VMSpec
	deleted     []string
	deleteCalls []deletedVMCall
	vms         []hyperv.VMInfo
}

func (f *fakeVMManager) EnsureAndStart(ctx context.Context, spec hyperv.VMSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, spec)
	f.vms = append(f.vms, hyperv.VMInfo{Name: spec.VMName, State: "Running"})
	return nil
}

func (f *fakeVMManager) Delete(ctx context.Context, vmName, vhdxPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, vmName)
	f.deleteCalls = append(f.deleteCalls, deletedVMCall{vmName: vmName, vhdxPath: vhdxPath})
	return nil
}

func (f *fakeVMManager) ListManaged(ctx context.Context, prefix string) ([]hyperv.VMInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]hyperv.VMInfo, len(f.vms))
	copy(out, f.vms)
	return out, nil
}

type fakeGuestClient struct {
	mu       sync.Mutex
	tasks    []string
	healthOk bool
}

func (f *fakeGuestClient) WaitForSSH(ctx context.Context, ip string, timeout time.Duration) error {
	return nil
}

func (f *fakeGuestClient) StartInteractiveTask(ctx context.Context, ip, taskName, logPath string, argv []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tasks = append(f.tasks, taskName)
	return nil
}

func (f *fakeGuestClient) RunOutput(ctx context.Context, ip string, argv []string) ([]byte, error) {
	return []byte("ok"), nil
}

func (f *fakeGuestClient) WaitForHealth(ctx context.Context, ip string, healthCmd []string, timeout time.Duration) error {
	return nil
}

func (f *fakeGuestClient) Exec(ctx context.Context, ip string, argv []string, attach api.AttachIO) error {
	return nil
}

func (f *fakeGuestClient) PortForward(ctx context.Context, ip string, port int32, stream io.ReadWriteCloser) error {
	return nil
}

func newTestConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		NodeName:          "test-hyperv-node",
		NodeIP:            "10.240.0.1",
		TemplateVHDX:      `C:\ProgramData\hyperv-vk\templates\win11-base.vhdx`,
		PodsDir:           t.TempDir(),
		DataDisksDir:      t.TempDir(),
		DataDiskMode:      "off",
		DefaultDataDiskGB: 20,
		VSwitch:           "hyperv-vk-vswitch",
		SubnetPrefix:      "10.240.0",
		GatewayIP:         "10.240.0.1",
		DNSServerIP:       "10.240.0.2",
		GPUPartition:      "auto",
		GPULowMMIOGB:      3,
		GPUHighMMIOGB:     32,
		SyncGPUDrivers:    true,
		GCOrphanVMs:       true,
	}.WithDefaults()
}

func TestResolveGPUConfig(t *testing.T) {
	cfg := newTestConfig(t)

	t.Run("uses defaults when pod has no annotations", func(t *testing.T) {
		got, err := cfg.ResolveGPUConfig(&corev1.Pod{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Mode != "auto" || got.LowMMIOGB != 3 || got.HighMMIOGB != 32 || !got.SyncDrivers || got.InstancePath != "" {
			t.Fatalf("unexpected defaults: %+v", got)
		}
	})

	t.Run("applies pod annotation overrides", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					AnnotationGPUPartition:    "true",
					AnnotationGPUInstancePath: `\\?\PCI#VEN_10DE&DEV_0000#test`,
					AnnotationGPULowMMIOGB:    "2",
					AnnotationGPUHighMMIOGB:   "16",
					AnnotationSyncGPUDrivers:  "false",
				},
			},
		}
		got, err := cfg.ResolveGPUConfig(pod)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Mode != "on" || got.LowMMIOGB != 2 || got.HighMMIOGB != 16 || got.SyncDrivers {
			t.Fatalf("unexpected resolved config: %+v", got)
		}
	})

	t.Run("rejects invalid mode and out-of-range MMIO", func(t *testing.T) {
		cases := []map[string]string{
			{AnnotationGPUPartition: "invalid"},
			{AnnotationGPULowMMIOGB: "99"},
			{AnnotationGPUHighMMIOGB: "0"},
			{AnnotationSyncGPUDrivers: "not-a-bool"},
		}
		for _, ann := range cases {
			if _, err := cfg.ResolveGPUConfig(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: ann}}); err == nil {
				t.Errorf("expected validation error for annotations %v", ann)
			}
		}
	})
}

func TestResolveTPMConfig(t *testing.T) {
	cfg := newTestConfig(t)

	t.Run("uses node default when pod has no annotation", func(t *testing.T) {
		got, err := cfg.ResolveTPMConfig(&corev1.Pod{})
		if err != nil || got {
			t.Fatalf("expected false by default, got %v err=%v", got, err)
		}

		onCfg := cfg
		onCfg.EnableTPM = true
		got, err = onCfg.ResolveTPMConfig(&corev1.Pod{})
		if err != nil || !got {
			t.Fatalf("expected true when node EnableTPM=true, got %v err=%v", got, err)
		}
	})

	t.Run("applies pod annotation overrides", func(t *testing.T) {
		onPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{AnnotationTPM: "on"},
			},
		}
		if got, err := cfg.ResolveTPMConfig(onPod); err != nil || !got {
			t.Fatalf("expected annotation=on to enable TPM, got %v err=%v", got, err)
		}

		onCfg := cfg
		onCfg.EnableTPM = true
		offPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{AnnotationTPM: "false"},
			},
		}
		if got, err := onCfg.ResolveTPMConfig(offPod); err != nil || got {
			t.Fatalf("expected annotation=false to override node EnableTPM=true, got %v err=%v", got, err)
		}
	})

	t.Run("rejects invalid annotation values", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{AnnotationTPM: "maybe"},
			},
		}
		if _, err := cfg.ResolveTPMConfig(pod); err == nil {
			t.Errorf("expected error for invalid %s annotation", AnnotationTPM)
		}
	})
}

func TestProviderCreateAndDeletePod(t *testing.T) {
	cfg := newTestConfig(t)
	vm := &fakeVMManager{}
	guest := &fakeGuestClient{healthOk: true}

	p, err := New(cfg, vm, guest)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	var notifications []*corev1.Pod
	p.NotifyPods(context.Background(), func(pod *corev1.Pod) {
		notifications = append(notifications, pod)
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "rc-dev",
			Name:      "win-desktop",
			Annotations: map[string]string{
				AnnotationGPUPartition: "on",
				AnnotationTPM:          "true",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "rc-kube",
					Image: "hyperv/win11:base",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("4"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("8Gi"),
						},
					},
				},
			},
		},
	}

	if err := p.CreatePod(context.Background(), pod); err != nil {
		t.Fatalf("CreatePod failed: %v", err)
	}
	if len(vm.started) != 1 {
		t.Fatalf("expected 1 started VM, got %d", len(vm.started))
	}
	if vm.started[0].GPU.Mode != "on" || !vm.started[0].EnableTPM || vm.started[0].MemoryGB != 4 || vm.started[0].MaxMemoryGB != 8 {
		t.Fatalf("unexpected VMSpec: %+v", vm.started[0])
	}
	if len(guest.tasks) != 1 || guest.tasks[0] != "rc-kube-serve" {
		t.Fatalf("expected rc-kube-serve task, got %v", guest.tasks)
	}

	gotPod, err := p.GetPod(context.Background(), "rc-dev", "win-desktop")
	if err != nil {
		t.Fatalf("GetPod failed: %v", err)
	}
	if gotPod.Status.Phase != corev1.PodRunning || gotPod.Status.PodIP != "10.240.0.50" {
		t.Fatalf("unexpected pod status: phase=%s ip=%s", gotPod.Status.Phase, gotPod.Status.PodIP)
	}
	if len(notifications) < 2 {
		t.Fatalf("expected Pending and Running notifications, got %d", len(notifications))
	}

	if err := p.DeletePod(context.Background(), pod); err != nil {
		t.Fatalf("DeletePod failed: %v", err)
	}
	if len(vm.deleted) != 1 || vm.deleted[0] != "rc-pod-rc-dev-win-desktop" {
		t.Fatalf("unexpected deleted VMs: %v", vm.deleted)
	}
	if _, err := os.Stat(filepath.Join(cfg.PodsDir, "rc-dev-win-desktop.json")); !os.IsNotExist(err) {
		t.Fatalf("expected state json to be deleted")
	}
}

func TestProviderReconcileCleansOrphansAndRehydratesLivePods(t *testing.T) {
	cfg := newTestConfig(t)
	vm := &fakeVMManager{
		vms: []hyperv.VMInfo{
			{Name: "rc-pod-rc-dev-alive", State: "Running"},
			{Name: "rc-pod-rc-dev-stale", State: "Running"},
			{Name: "rc-pod-rc-dev-untracked", State: "Off"},
		},
	}
	guest := &fakeGuestClient{healthOk: true}

	// Pre-populate persisted states from before a provider restart.
	if err := os.WriteFile(filepath.Join(cfg.PodsDir, "rc-dev-alive.json"), []byte(`{"namespace":"rc-dev","name":"alive","vmName":"rc-pod-rc-dev-alive","vhdxPath":"alive.vhdx","ip":"10.240.0.50","octet":50}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.PodsDir, "rc-dev-stale.json"), []byte(`{"namespace":"rc-dev","name":"stale","vmName":"rc-pod-rc-dev-stale","vhdxPath":"stale.vhdx","dataDiskPath":"stale-data.vhdx","ip":"10.240.0.51","octet":51}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := New(cfg, vm, guest)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	livePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "alive"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.240.0.50"},
	}

	if err := p.Reconcile(context.Background(), []*corev1.Pod{livePod}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Live pod should be rehydrated and queryable.
	got, err := p.GetPod(context.Background(), "rc-dev", "alive")
	if err != nil {
		t.Fatalf("expected alive pod to be rehydrated: %v", err)
	}
	if got.Status.Phase != corev1.PodRunning {
		t.Fatalf("unexpected phase: %s", got.Status.Phase)
	}

	// Stale state and untracked orphan VM should both be deleted, without deleting persistent data disks.
	if _, err := p.GetPod(context.Background(), "rc-dev", "stale"); err == nil {
		t.Fatalf("expected stale pod to be evicted")
	}
	if len(vm.deleted) != 2 {
		t.Fatalf("expected 2 orphan VMs deleted (stale + untracked), got %v", vm.deleted)
	}
	for _, call := range vm.deleteCalls {
		if call.vhdxPath == "stale-data.vhdx" {
			t.Fatalf("reconcile must never pass persistent data disk to vm.Delete: %+v", call)
		}
	}
}

func TestMonitorVMsMarksStoppedVMFailed(t *testing.T) {
	cfg := newTestConfig(t)
	vm := &fakeVMManager{}
	guest := &fakeGuestClient{healthOk: true}

	p, err := New(cfg, vm, guest)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	var lastPod *corev1.Pod
	p.NotifyPods(context.Background(), func(pod *corev1.Pod) {
		lastPod = pod
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "watched"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "rc-kube", Image: "hyperv/win11:base"}}},
	}
	if err := p.CreatePod(context.Background(), pod); err != nil {
		t.Fatalf("CreatePod failed: %v", err)
	}

	// Simulate VM crashing/powering off on host.
	vm.mu.Lock()
	vm.vms[0].State = "Off"
	vm.mu.Unlock()

	p.checkVMHealthOnce(context.Background())

	if lastPod == nil || lastPod.Status.Phase != corev1.PodFailed || lastPod.Status.Reason != "VMStopped" {
		t.Fatalf("expected VMStopped Failed notification, got %+v", lastPod)
	}
}

func TestResolveDataDiskConfig(t *testing.T) {
	baseCfg := newTestConfig(t)
	baseCfg.DataDisksDir = `C:\ProgramData\hyperv-vk\data`

	t.Run("disabled by default when mode is off", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "rc-dev",
				Name:      "win-desktop-0",
				Labels:    map[string]string{LabelWorkspace: "win-desktop"},
			},
		}
		got, err := baseCfg.ResolveDataDiskConfig(pod)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Enabled {
			t.Fatalf("expected data disk disabled when mode=off without annotation, got %+v", got)
		}
	})

	t.Run("annotation on uses workspace label when present", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "rc-dev",
				Name:      "win-desktop-pod-abc",
				Labels:    map[string]string{LabelWorkspace: "win-desktop"},
				Annotations: map[string]string{
					AnnotationDataDisk:       "on",
					AnnotationDataDiskSizeGB: "50",
				},
			},
		}
		got, err := baseCfg.ResolveDataDiskConfig(pod)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantPath := `C:\ProgramData\hyperv-vk\data\rc-dev-win-desktop.vhdx`
		if !got.Enabled || got.Path != wantPath || got.SizeGB != 50 || got.MountPath != `C:\home\agent` {
			t.Fatalf("unexpected data disk config: %+v", got)
		}
	})

	t.Run("annotation on falls back to namespace-pod without workspace label", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "rc-dev",
				Name:      "standalone-pod",
				Annotations: map[string]string{
					AnnotationDataDisk: "true",
				},
			},
		}
		got, err := baseCfg.ResolveDataDiskConfig(pod)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantPath := `C:\ProgramData\hyperv-vk\data\rc-dev-standalone-pod.vhdx`
		if !got.Enabled || got.Path != wantPath || got.SizeGB != 20 {
			t.Fatalf("unexpected data disk config: %+v", got)
		}
	})

	t.Run("explicit disk name strips duplicate vhdx suffix", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "rc-dev",
				Name:      "pod-a",
				Annotations: map[string]string{
					AnnotationDataDisk: "shared-team-disk.vhdx",
				},
			},
		}
		got, err := baseCfg.ResolveDataDiskConfig(pod)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantPath := `C:\ProgramData\hyperv-vk\data\shared-team-disk.vhdx`
		if !got.Enabled || got.Path != wantPath {
			t.Fatalf("unexpected data disk config: %+v", got)
		}
	})

	t.Run("auto mode enables for workspace pods and disables for non-workspace pods", func(t *testing.T) {
		autoCfg := baseCfg
		autoCfg.DataDiskMode = "auto"

		wsPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "rc-dev",
				Name:      "ws-pod-1",
				Labels:    map[string]string{LabelWorkspace: "devbox"},
			},
		}
		got, err := autoCfg.ResolveDataDiskConfig(wsPod)
		if err != nil || !got.Enabled || got.Path != `C:\ProgramData\hyperv-vk\data\rc-dev-devbox.vhdx` {
			t.Fatalf("expected auto mode to enable workspace pod data disk, got %+v err=%v", got, err)
		}

		plainPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "plain-pod"},
		}
		got, err = autoCfg.ResolveDataDiskConfig(plainPod)
		if err != nil || got.Enabled {
			t.Fatalf("expected auto mode to keep non-workspace pod disabled, got %+v err=%v", got, err)
		}

		optOutPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "rc-dev",
				Name:        "ws-pod-optout",
				Labels:      map[string]string{LabelWorkspace: "devbox"},
				Annotations: map[string]string{AnnotationDataDisk: "off"},
			},
		}
		got, err = autoCfg.ResolveDataDiskConfig(optOutPod)
		if err != nil || got.Enabled {
			t.Fatalf("expected explicit annotation=off to disable data disk in auto mode, got %+v err=%v", got, err)
		}
	})

	t.Run("on mode enables for all pods unless opted out", func(t *testing.T) {
		onCfg := baseCfg
		onCfg.DataDiskMode = "on"

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "any-pod"},
		}
		got, err := onCfg.ResolveDataDiskConfig(pod)
		if err != nil || !got.Enabled || got.Path != `C:\ProgramData\hyperv-vk\data\rc-dev-any-pod.vhdx` {
			t.Fatalf("expected on mode to enable data disk, got %+v err=%v", got, err)
		}

		optOut := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "rc-dev",
				Name:        "any-pod",
				Annotations: map[string]string{AnnotationDataDisk: "off"},
			},
		}
		got, err = onCfg.ResolveDataDiskConfig(optOut)
		if err != nil || got.Enabled {
			t.Fatalf("expected annotation=off to override on mode, got %+v err=%v", got, err)
		}
	})

	t.Run("rejects invalid size, unsafe name, or missing data-disks-dir", func(t *testing.T) {
		invalidPods := []*corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "p", Annotations: map[string]string{AnnotationDataDisk: "on", AnnotationDataDiskSizeGB: "0"}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "p", Annotations: map[string]string{AnnotationDataDisk: "on", AnnotationDataDiskSizeGB: "99999"}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "p", Annotations: map[string]string{AnnotationDataDisk: "on", AnnotationDataDiskSizeGB: "big"}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "p", Annotations: map[string]string{AnnotationDataDisk: "../escape"}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "p", Annotations: map[string]string{AnnotationDataDisk: `sub\dir`}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "rc-dev", Name: "p", Annotations: map[string]string{AnnotationDataDisk: ".hidden"}}},
		}
		for _, pod := range invalidPods {
			if _, err := baseCfg.ResolveDataDiskConfig(pod); err == nil {
				t.Errorf("expected error for annotations %v", pod.Annotations)
			}
		}

		noDirCfg := baseCfg
		noDirCfg.DataDisksDir = ""
		if _, err := noDirCfg.ResolveDataDiskConfig(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "rc-dev",
				Name:        "p",
				Annotations: map[string]string{AnnotationDataDisk: "on"},
			},
		}); err == nil {
			t.Errorf("expected error when data-disks-dir is empty and data disk is enabled")
		}
	})
}

func TestProviderDataDiskPersistsAcrossPodRecreateAndSafeDelete(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.DataDiskMode = "auto"
	vm := &fakeVMManager{}
	guest := &fakeGuestClient{healthOk: true}

	p, err := New(cfg, vm, guest)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "rc-dev",
			Name:      "win-desktop-pod-1",
			Labels:    map[string]string{LabelWorkspace: "win-desktop"},
			Annotations: map[string]string{
				AnnotationDataDiskSizeGB: "30",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "rc-kube", Image: "hyperv/win11:base"}},
		},
	}

	if err := p.CreatePod(context.Background(), pod1); err != nil {
		t.Fatalf("CreatePod pod1 failed: %v", err)
	}
	if len(vm.started) != 1 {
		t.Fatalf("expected 1 VM started, got %d", len(vm.started))
	}
	wantDataDisk := filepath.Join(cfg.DataDisksDir, "rc-dev-win-desktop.vhdx")
	if !vm.started[0].DataDisk.Enabled || vm.started[0].DataDisk.Path != wantDataDisk || vm.started[0].DataDisk.SizeGB != 30 {
		t.Fatalf("unexpected pod1 DataDisk spec: %+v", vm.started[0].DataDisk)
	}

	// Simulate an existing persistent data VHDX on disk.
	if err := os.WriteFile(wantDataDisk, []byte("persistent-vhdx-content"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Delete pod1: must only target the ephemeral OS differencing disk, never the data disk.
	if err := p.DeletePod(context.Background(), pod1); err != nil {
		t.Fatalf("DeletePod pod1 failed: %v", err)
	}
	if len(vm.deleteCalls) != 1 {
		t.Fatalf("expected 1 delete call, got %d", len(vm.deleteCalls))
	}
	wantOSDisk := filepath.Join(cfg.PodsDir, "rc-dev-win-desktop-pod-1.vhdx")
	if vm.deleteCalls[0].vhdxPath != wantOSDisk {
		t.Fatalf("expected Delete to target OS differencing VHDX %q, got %q", wantOSDisk, vm.deleteCalls[0].vhdxPath)
	}
	if _, err := os.Stat(wantDataDisk); err != nil {
		t.Fatalf("persistent data VHDX must remain intact after DeletePod: %v", err)
	}

	// Recreate workspace with a new Pod name: must reuse the exact same persistent data VHDX.
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "rc-dev",
			Name:      "win-desktop-pod-2",
			Labels:    map[string]string{LabelWorkspace: "win-desktop"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "rc-kube", Image: "hyperv/win11:base"}},
		},
	}
	if err := p.CreatePod(context.Background(), pod2); err != nil {
		t.Fatalf("CreatePod pod2 failed: %v", err)
	}
	if len(vm.started) != 2 {
		t.Fatalf("expected 2 VMs started, got %d", len(vm.started))
	}
	if !vm.started[1].DataDisk.Enabled || vm.started[1].DataDisk.Path != wantDataDisk {
		t.Fatalf("expected recreated workspace pod to reuse %q, got %+v", wantDataDisk, vm.started[1].DataDisk)
	}
}

func TestConfigureNodeSetsTPMLabel(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.EnableTPM = true
	p, err := New(cfg, &fakeVMManager{}, &fakeGuestClient{healthOk: true})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	node := &corev1.Node{}
	p.ConfigureNode(node)
	if node.Labels[LabelTPM] != "true" {
		t.Fatalf("expected node label %s=true, got %q", LabelTPM, node.Labels[LabelTPM])
	}
}
