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

	"github.com/LemonNekoGH/windows-hyperv-kubelet/internal/hyperv"
)

type fakeVMManager struct {
	mu      sync.Mutex
	started []hyperv.VMSpec
	deleted []string
	vms     []hyperv.VMInfo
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
		NodeName:       "test-hyperv-node",
		NodeIP:         "10.240.0.1",
		TemplateVHDX:   `C:\ProgramData\hyperv-vk\templates\win11-base.vhdx`,
		PodsDir:        t.TempDir(),
		VSwitch:        "hyperv-vk-vswitch",
		SubnetPrefix:   "10.240.0",
		GatewayIP:      "10.240.0.1",
		DNSServerIP:    "10.240.0.2",
		GPUPartition:   "auto",
		GPULowMMIOGB:   1,
		GPUHighMMIOGB:  8,
		SyncGPUDrivers: true,
		GCOrphanVMs:    true,
	}.WithDefaults()
}

func TestResolveGPUConfig(t *testing.T) {
	cfg := newTestConfig(t)

	t.Run("uses defaults when pod has no annotations", func(t *testing.T) {
		got, err := cfg.ResolveGPUConfig(&corev1.Pod{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Mode != "auto" || got.LowMMIOGB != 1 || got.HighMMIOGB != 8 || !got.SyncDrivers || got.InstancePath != "" {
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
	if vm.started[0].GPU.Mode != "on" || vm.started[0].MemoryGB != 4 || vm.started[0].MaxMemoryGB != 8 {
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
	if err := os.WriteFile(filepath.Join(cfg.PodsDir, "rc-dev-stale.json"), []byte(`{"namespace":"rc-dev","name":"stale","vmName":"rc-pod-rc-dev-stale","vhdxPath":"stale.vhdx","ip":"10.240.0.51","octet":51}`), 0o600); err != nil {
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

	// Stale state and untracked orphan VM should both be deleted.
	if _, err := p.GetPod(context.Background(), "rc-dev", "stale"); err == nil {
		t.Fatalf("expected stale pod to be evicted")
	}
	if len(vm.deleted) != 2 {
		t.Fatalf("expected 2 orphan VMs deleted (stale + untracked), got %v", vm.deleted)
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
