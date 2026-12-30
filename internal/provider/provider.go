package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/LemonNekoGH/hyperv-vk/internal/hyperv"
)

// VMManager is the Hyper-V host interface consumed by Provider.
type VMManager interface {
	EnsureAndStart(ctx context.Context, spec hyperv.VMSpec) error
	Delete(ctx context.Context, vmName, vhdxPath string) error
	ListManaged(ctx context.Context, prefix string) ([]hyperv.VMInfo, error)
}

// GuestClient is the guest SSH/TCP interface consumed by Provider.
type GuestClient interface {
	WaitForSSH(ctx context.Context, ip string, timeout time.Duration) error
	StartInteractiveTask(ctx context.Context, ip, taskName, logPath string, argv []string) error
	RunOutput(ctx context.Context, ip string, argv []string) ([]byte, error)
	WaitForHealth(ctx context.Context, ip string, healthCmd []string, timeout time.Duration) error
	Exec(ctx context.Context, ip string, argv []string, attach api.AttachIO) error
	PortForward(ctx context.Context, ip string, port int32, stream io.ReadWriteCloser) error
}

type vmPodState struct {
	Namespace    string      `json:"namespace"`
	Name         string      `json:"name"`
	VMName       string      `json:"vmName"`
	VHDXPath     string      `json:"vhdxPath"`
	DataDiskPath string      `json:"dataDiskPath,omitempty"`
	IP           string      `json:"ip"`
	Octet        int         `json:"octet"`
	Pod          *corev1.Pod `json:"-"`
}

// Provider implements Virtual Kubelet's PodLifecycleHandler and PodNotifier interfaces
// by mapping each scheduled Kubernetes Pod 1:1 to a Hyper-V Windows VM.
type Provider struct {
	cfg   Config
	vm    VMManager
	guest GuestClient

	mu       sync.Mutex
	pods     map[string]*vmPodState
	usedIPs  map[int]string
	notifyFn func(*corev1.Pod)
}

// New validates cfg, initializes the state directory, reloads persisted Pod states,
// and returns a Provider ready for node registration.
func New(cfg Config, vm VMManager, guest GuestClient) (*Provider, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid provider config: %w", err)
	}
	if vm == nil {
		return nil, fmt.Errorf("vm manager is required")
	}
	if guest == nil {
		return nil, fmt.Errorf("guest client is required")
	}
	if err := os.MkdirAll(cfg.PodsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create pods dir %s: %w", cfg.PodsDir, err)
	}

	p := &Provider{
		cfg:     cfg,
		vm:      vm,
		guest:   guest,
		pods:    make(map[string]*vmPodState),
		usedIPs: make(map[int]string),
	}
	p.loadPersistedStates()
	return p, nil
}

func (p *Provider) loadPersistedStates() {
	entries, err := os.ReadDir(p.cfg.PodsDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(p.cfg.PodsDir, e.Name()))
		if err != nil {
			continue
		}
		var st vmPodState
		if err := json.Unmarshal(raw, &st); err != nil {
			continue
		}
		key := podKey(st.Namespace, st.Name)
		p.pods[key] = &st
		if st.Octet > 0 {
			p.usedIPs[st.Octet] = key
		}
	}
}

// Reconcile aligns persisted Pod states and host Hyper-V VMs against the live Pods
// assigned to this node in Kubernetes. Stale VMs/VHDXs whose Pods no longer exist
// are cleaned up when Config.GCOrphanVMs is enabled.
func (p *Provider) Reconcile(ctx context.Context, activePods []*corev1.Pod) error {
	liveByKey := make(map[string]*corev1.Pod, len(activePods))
	liveVMNames := make(map[string]struct{}, len(activePods))
	for _, pod := range activePods {
		if pod == nil {
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		key := podKey(pod.Namespace, pod.Name)
		liveByKey[key] = pod
		liveVMNames[p.vmNameForPod(pod.Namespace, pod.Name)] = struct{}{}
	}

	hostVMs, err := p.vm.ListManaged(ctx, p.cfg.VMPrefix)
	if err != nil {
		return fmt.Errorf("reconcile list managed vms: %w", err)
	}
	vmStateByName := make(map[string]string, len(hostVMs))
	for _, info := range hostVMs {
		vmStateByName[info.Name] = info.State
	}

	var orphans []*vmPodState
	p.mu.Lock()
	for key, st := range p.pods {
		if livePod, ok := liveByKey[key]; ok {
			st.Pod = livePod.DeepCopy()
			continue
		}
		if p.cfg.GCOrphanVMs {
			orphans = append(orphans, st)
			delete(p.pods, key)
			delete(p.usedIPs, st.Octet)
		}
	}
	p.mu.Unlock()

	for _, st := range orphans {
		log.Printf("[Reconcile] cleaning orphan pod state %s/%s (vm=%s)", st.Namespace, st.Name, st.VMName)
		_ = p.vm.Delete(ctx, st.VMName, st.VHDXPath)
		_ = os.Remove(p.stateFilePath(st.Namespace, st.Name))
		delete(vmStateByName, st.VMName)
	}

	if p.cfg.GCOrphanVMs {
		for vmName := range vmStateByName {
			if _, ok := liveVMNames[vmName]; ok {
				continue
			}
			suffix := strings.TrimPrefix(vmName, p.cfg.VMPrefix)
			vhdxPath := filepath.Join(p.cfg.PodsDir, suffix+".vhdx")
			log.Printf("[Reconcile] cleaning untracked orphan Hyper-V VM %s", vmName)
			_ = p.vm.Delete(ctx, vmName, vhdxPath)
		}
	}
	return nil
}

// MonitorVMs periodically checks Hyper-V VM states and notifies Kubernetes if a
// running Pod's VM unexpectedly powers off.
func (p *Provider) MonitorVMs(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.checkVMHealthOnce(ctx)
		}
	}
}

func (p *Provider) checkVMHealthOnce(ctx context.Context) {
	hostVMs, err := p.vm.ListManaged(ctx, p.cfg.VMPrefix)
	if err != nil {
		log.Printf("[MonitorVMs] list managed vms failed: %v", err)
		return
	}
	stateByName := make(map[string]string, len(hostVMs))
	for _, info := range hostVMs {
		stateByName[info.Name] = info.State
	}

	var stopped []*corev1.Pod
	now := metav1.Now()
	p.mu.Lock()
	for _, st := range p.pods {
		if st.Pod == nil || st.Pod.Status.Phase != corev1.PodRunning {
			continue
		}
		vmState, exists := stateByName[st.VMName]
		if !exists || strings.EqualFold(vmState, "Off") {
			st.Pod.Status.Phase = corev1.PodFailed
			st.Pod.Status.Reason = "VMStopped"
			st.Pod.Status.Message = fmt.Sprintf("Hyper-V VM %s is not running (state=%q)", st.VMName, vmState)
			st.Pod.Status.Conditions = []corev1.PodCondition{
				{
					Type:               corev1.PodReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now,
					Reason:             "VMStopped",
					Message:            st.Pod.Status.Message,
				},
			}
			stopped = append(stopped, st.Pod.DeepCopy())
		}
	}
	p.mu.Unlock()

	for _, pod := range stopped {
		log.Printf("[MonitorVMs] marking %s/%s Failed: %s", pod.Namespace, pod.Name, pod.Status.Message)
		p.notify(pod)
	}
}

// ConfigureNode populates labels, capacity, addresses, and conditions for the virtual Node.
func (p *Provider) ConfigureNode(n *corev1.Node) {
	if n.Labels == nil {
		n.Labels = make(map[string]string)
	}
	n.Labels[corev1.LabelOSStable] = "windows"
	n.Labels["beta.kubernetes.io/os"] = "windows"
	n.Labels[corev1.LabelArchStable] = "amd64"
	n.Labels["beta.kubernetes.io/arch"] = "amd64"
	n.Labels[corev1.LabelHostname] = p.cfg.NodeName
	n.Labels["type"] = "virtual-kubelet"
	n.Labels["virtual-kubelet.io/provider"] = "hyperv"
	if mode, err := NormalizeGPUMode(p.cfg.GPUPartition); err == nil {
		n.Labels[LabelGPUPartition] = mode
	}
	if mode, err := NormalizeDataDiskMode(p.cfg.DataDiskMode); err == nil {
		n.Labels[LabelDataDiskMode] = mode
	}
	n.Labels[LabelTPM] = fmt.Sprintf("%t", p.cfg.EnableTPM)
	n.Labels[corev1.LabelNodeExcludeBalancers] = "true"

	capacity := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse(fmt.Sprintf("%d", p.cfg.CapacityCPU)),
		corev1.ResourceMemory:           resource.MustParse(fmt.Sprintf("%dGi", p.cfg.CapacityMemGB)),
		corev1.ResourceEphemeralStorage: resource.MustParse(fmt.Sprintf("%dGi", p.cfg.CapacityDiskGB)),
		corev1.ResourcePods:             resource.MustParse(fmt.Sprintf("%d", p.cfg.CapacityPods)),
	}
	n.Status.Capacity = capacity
	n.Status.Allocatable = capacity
	n.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: p.cfg.NodeIP},
		{Type: corev1.NodeHostName, Address: p.cfg.NodeName},
	}
	n.Status.DaemonEndpoints = corev1.NodeDaemonEndpoints{
		KubeletEndpoint: corev1.DaemonEndpoint{Port: int32(p.cfg.ListenPort)},
	}
	n.Status.NodeInfo.OperatingSystem = "windows"
	n.Status.NodeInfo.Architecture = "amd64"
	n.Status.NodeInfo.OSImage = p.cfg.OSImageLabel
	n.Status.NodeInfo.ContainerRuntimeVersion = "hyperv://windows"
	now := metav1.Now()
	n.Status.Conditions = []corev1.NodeCondition{
		{
			Type:               corev1.NodeReady,
			Status:             corev1.ConditionTrue,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletReady",
			Message:            "hyperv-vk is ready",
		},
		{
			Type:               corev1.NodeMemoryPressure,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletHasSufficientMemory",
		},
		{
			Type:               corev1.NodeDiskPressure,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletHasNoDiskPressure",
		},
		{
			Type:               corev1.NodePIDPressure,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletHasSufficientPID",
		},
		{
			Type:               corev1.NodeNetworkUnavailable,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "RouteCreated",
		},
	}
}

func (p *Provider) NotifyPods(ctx context.Context, cb func(*corev1.Pod)) {
	p.mu.Lock()
	p.notifyFn = cb
	p.mu.Unlock()
}

func (p *Provider) notify(pod *corev1.Pod) {
	p.mu.Lock()
	cb := p.notifyFn
	p.mu.Unlock()
	if cb != nil && pod != nil {
		cb(pod.DeepCopy())
	}
}

func podKey(ns, name string) string { return ns + "/" + name }

func (p *Provider) vmNameForPod(ns, name string) string {
	return fmt.Sprintf("%s%s-%s", p.cfg.VMPrefix, ns, name)
}

func (p *Provider) stateFilePath(ns, name string) string {
	return filepath.Join(p.cfg.PodsDir, fmt.Sprintf("%s-%s.json", ns, name))
}

func (p *Provider) allocateState(pod *corev1.Pod) (*vmPodState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := podKey(pod.Namespace, pod.Name)
	if st, ok := p.pods[key]; ok {
		st.Pod = pod.DeepCopy()
		return st, nil
	}

	octet := 0
	for cand := p.cfg.BaseIPOctet; cand < p.cfg.MaxIPOctet; cand++ {
		if _, taken := p.usedIPs[cand]; !taken {
			octet = cand
			break
		}
	}
	if octet == 0 {
		return nil, fmt.Errorf("no free VM IP octets available in [%d, %d)", p.cfg.BaseIPOctet, p.cfg.MaxIPOctet)
	}

	st := &vmPodState{
		Namespace: pod.Namespace,
		Name:      pod.Name,
		VMName:    p.vmNameForPod(pod.Namespace, pod.Name),
		VHDXPath:  filepath.Join(p.cfg.PodsDir, fmt.Sprintf("%s-%s.vhdx", pod.Namespace, pod.Name)),
		IP:        fmt.Sprintf("%s.%d", p.cfg.SubnetPrefix, octet),
		Octet:     octet,
		Pod:       pod.DeepCopy(),
	}
	p.pods[key] = st
	p.usedIPs[octet] = key

	raw, _ := json.MarshalIndent(st, "", "  ")
	_ = os.WriteFile(p.stateFilePath(pod.Namespace, pod.Name), raw, 0o600)
	return st, nil
}

func (p *Provider) resolveResources(pod *corev1.Pod) (vcpus, memGB, maxMemGB int) {
	vcpus = p.cfg.DefaultVCPUs
	memGB = p.cfg.DefaultMemoryGB
	maxMemGB = p.cfg.DefaultMaxMemGB
	if pod == nil || len(pod.Spec.Containers) == 0 {
		return vcpus, memGB, maxMemGB
	}
	res := pod.Spec.Containers[0].Resources
	if q := res.Requests.Cpu(); q != nil && !q.IsZero() {
		if c := int(q.Value()); c >= 1 && c <= p.cfg.CapacityCPU {
			vcpus = c
		}
	}
	if q := res.Requests.Memory(); q != nil && !q.IsZero() {
		gb := int(q.Value() / (1024 * 1024 * 1024))
		if gb >= p.cfg.MinMemoryGB && gb <= p.cfg.MaxVMMemoryGB {
			memGB = gb
		}
	}
	if q := res.Limits.Memory(); q != nil && !q.IsZero() {
		gb := int(q.Value() / (1024 * 1024 * 1024))
		if gb >= memGB && gb <= p.cfg.MaxVMMemoryGB {
			maxMemGB = gb
		}
	}
	if maxMemGB < memGB {
		maxMemGB = memGB
	}
	return vcpus, memGB, maxMemGB
}

func (p *Provider) CreatePod(ctx context.Context, pod *corev1.Pod) error {
	key := podKey(pod.Namespace, pod.Name)
	log.Printf("[CreatePod] %s starting", key)

	st, err := p.allocateState(pod)
	if err != nil {
		return err
	}

	now := metav1.Now()
	p.mu.Lock()
	st.Pod.Status = corev1.PodStatus{
		Phase:     corev1.PodPending,
		HostIP:    p.cfg.NodeIP,
		PodIP:     st.IP,
		PodIPs:    []corev1.PodIP{{IP: st.IP}},
		StartTime: &now,
		Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: corev1.PodInitialized, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now, Reason: "VMBooting", Message: "Starting Hyper-V Windows VM"},
			{Type: corev1.ContainersReady, Status: corev1.ConditionFalse, LastTransitionTime: now, Reason: "VMBooting"},
		},
	}
	pendingCopy := st.Pod.DeepCopy()
	p.mu.Unlock()
	p.notify(pendingCopy)

	gpuCfg, err := p.cfg.ResolveGPUConfig(pod)
	if err != nil {
		log.Printf("[CreatePod] %s invalid GPU-P configuration: %v", key, err)
		p.setPodFailed(st, err)
		return err
	}

	enableTPM, err := p.cfg.ResolveTPMConfig(pod)
	if err != nil {
		log.Printf("[CreatePod] %s invalid vTPM configuration: %v", key, err)
		p.setPodFailed(st, err)
		return err
	}

	dataDiskCfg, err := p.cfg.ResolveDataDiskConfig(pod)
	if err != nil {
		log.Printf("[CreatePod] %s invalid data disk configuration: %v", key, err)
		p.setPodFailed(st, err)
		return err
	}
	if dataDiskCfg.Enabled {
		p.mu.Lock()
		st.DataDiskPath = dataDiskCfg.Path
		raw, _ := json.MarshalIndent(st, "", "  ")
		_ = os.WriteFile(p.stateFilePath(st.Namespace, st.Name), raw, 0o600)
		p.mu.Unlock()
		log.Printf("[CreatePod] %s attaching persistent data disk %s (%dGB -> %s)", key, dataDiskCfg.Path, dataDiskCfg.SizeGB, dataDiskCfg.MountPath)
	}

	vcpus, memGB, maxMemGB := p.resolveResources(pod)
	spec := hyperv.VMSpec{
		VMName:       st.VMName,
		VHDXPath:     st.VHDXPath,
		TemplateVHDX: p.cfg.TemplateVHDX,
		VSwitch:      p.cfg.VSwitch,
		IP:           st.IP,
		GatewayIP:    p.cfg.GatewayIP,
		DNSServerIP:  p.cfg.DNSServerIP,
		Hostname:     st.Name,
		VCPUs:        vcpus,
		MemoryGB:     memGB,
		MinMemoryGB:  p.cfg.MinMemoryGB,
		MaxMemoryGB:  maxMemGB,
		EnableTPM:    enableTPM,
		GPU:          gpuCfg,
		DataDisk:     dataDiskCfg,
	}

	if err := p.vm.EnsureAndStart(ctx, spec); err != nil {
		log.Printf("[CreatePod] %s EnsureAndStart failed: %v", key, err)
		p.setPodFailed(st, err)
		return err
	}

	log.Printf("[CreatePod] %s waiting for SSH at %s:22", key, st.IP)
	if err := p.guest.WaitForSSH(ctx, st.IP, p.cfg.SSHWaitTimeout); err != nil {
		log.Printf("[CreatePod] %s SSH wait failed: %v", key, err)
		p.setPodFailed(st, err)
		return err
	}

	if len(pod.Spec.Containers) > 0 {
		c := pod.Spec.Containers[0]
		argv := append([]string{}, c.Command...)
		argv = append(argv, c.Args...)
		if len(argv) == 0 {
			argv = []string{"rc-kube.exe", "serve", "--socket", `\\.\pipe\rc-kube`, "--state-dir", `C:\home\agent\.rc\processes`}
		}
		log.Printf("[CreatePod] %s launching container %s: %v", key, c.Name, argv)

		_, _ = p.guest.RunOutput(ctx, st.IP, []string{"cmd.exe", "/c", `mkdir C:\home\agent\.rc\processes C:\run\rc C:\rc\logs 2>nul & exit /b 0`})

		if err := p.guest.StartInteractiveTask(ctx, st.IP, "rc-kube-serve", `C:\rc\logs\rc-kube.log`, argv); err != nil {
			log.Printf("[CreatePod] %s start container failed: %v", key, err)
			p.setPodFailed(st, err)
			return err
		}

		healthCmd := []string{"rc-kube.exe", "health", "--socket", `\\.\pipe\rc-kube`}
		if c.ReadinessProbe != nil && c.ReadinessProbe.Exec != nil && len(c.ReadinessProbe.Exec.Command) > 0 {
			healthCmd = c.ReadinessProbe.Exec.Command
		}
		if err := p.guest.WaitForHealth(ctx, st.IP, healthCmd, p.cfg.HealthTimeout); err != nil {
			log.Printf("[CreatePod] %s health check failed: %v", key, err)
			p.setPodFailed(st, err)
			return err
		}
	}

	readyAt := metav1.Now()
	cStatuses := make([]corev1.ContainerStatus, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		cStatuses = append(cStatuses, corev1.ContainerStatus{
			Name:        c.Name,
			Image:       c.Image,
			Ready:       true,
			Started:     boolPtr(true),
			ContainerID: "hyperv://" + st.VMName,
			State: corev1.ContainerState{
				Running: &corev1.ContainerStateRunning{StartedAt: readyAt},
			},
		})
	}

	p.mu.Lock()
	st.Pod.Status = corev1.PodStatus{
		Phase:             corev1.PodRunning,
		HostIP:            p.cfg.NodeIP,
		PodIP:             st.IP,
		PodIPs:            []corev1.PodIP{{IP: st.IP}},
		StartTime:         &now,
		ContainerStatuses: cStatuses,
		Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: corev1.PodInitialized, Status: corev1.ConditionTrue, LastTransitionTime: readyAt},
			{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: readyAt},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue, LastTransitionTime: readyAt},
		},
	}
	podCopy := st.Pod.DeepCopy()
	p.mu.Unlock()

	log.Printf("[CreatePod] %s READY at %s (VM=%s)", key, st.IP, st.VMName)
	p.notify(podCopy)
	return nil
}

func (p *Provider) setPodFailed(st *vmPodState, err error) {
	now := metav1.Now()
	p.mu.Lock()
	st.Pod.Status.Phase = corev1.PodFailed
	st.Pod.Status.Message = err.Error()
	st.Pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now, Reason: "VMError", Message: err.Error()},
	}
	podCopy := st.Pod.DeepCopy()
	p.mu.Unlock()
	p.notify(podCopy)
}

func (p *Provider) UpdatePod(ctx context.Context, pod *corev1.Pod) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := podKey(pod.Namespace, pod.Name)
	if st, ok := p.pods[key]; ok {
		prevStatus := st.Pod.Status
		st.Pod = pod.DeepCopy()
		st.Pod.Status = prevStatus
	}
	return nil
}

func (p *Provider) DeletePod(ctx context.Context, pod *corev1.Pod) error {
	key := podKey(pod.Namespace, pod.Name)
	log.Printf("[DeletePod] %s", key)

	p.mu.Lock()
	st, ok := p.pods[key]
	if ok {
		delete(p.pods, key)
		delete(p.usedIPs, st.Octet)
	}
	p.mu.Unlock()

	if !ok {
		return nil
	}
	_ = p.vm.Delete(ctx, st.VMName, st.VHDXPath)
	_ = os.Remove(p.stateFilePath(st.Namespace, st.Name))

	now := metav1.Now()
	podCopy := pod.DeepCopy()
	podCopy.Status.Phase = corev1.PodSucceeded
	podCopy.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now, Reason: "PodCompleted"},
	}
	p.notify(podCopy)
	return nil
}

func (p *Provider) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.pods[podKey(namespace, name)]
	if !ok || st.Pod == nil {
		return nil, errdefs.NotFoundf("pod %s/%s not found", namespace, name)
	}
	return st.Pod.DeepCopy(), nil
}

func (p *Provider) GetPodStatus(ctx context.Context, namespace, name string) (*corev1.PodStatus, error) {
	pod, err := p.GetPod(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	return pod.Status.DeepCopy(), nil
}

func (p *Provider) GetPods(ctx context.Context) ([]*corev1.Pod, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*corev1.Pod, 0, len(p.pods))
	for _, st := range p.pods {
		if st.Pod != nil {
			out = append(out, st.Pod.DeepCopy())
		}
	}
	return out, nil
}

func (p *Provider) GetContainerLogs(ctx context.Context, namespace, podName, containerName string, opts api.ContainerLogOpts) (io.ReadCloser, error) {
	p.mu.Lock()
	st, ok := p.pods[podKey(namespace, podName)]
	p.mu.Unlock()
	if !ok {
		return nil, errdefs.NotFoundf("pod %s/%s not found", namespace, podName)
	}
	out, err := p.guest.RunOutput(ctx, st.IP, []string{"cmd.exe", "/c", `type C:\rc\logs\rc-kube.log`})
	if err != nil {
		return io.NopCloser(strings.NewReader("")), nil
	}
	return io.NopCloser(bytes.NewReader(out)), nil
}

func (p *Provider) RunInContainer(ctx context.Context, namespace, podName, containerName string, cmd []string, attach api.AttachIO) error {
	p.mu.Lock()
	st, ok := p.pods[podKey(namespace, podName)]
	p.mu.Unlock()
	if !ok {
		return errdefs.NotFoundf("pod %s/%s not found", namespace, podName)
	}
	return p.guest.Exec(ctx, st.IP, cmd, attach)
}

func (p *Provider) AttachToContainer(ctx context.Context, namespace, podName, containerName string, attach api.AttachIO) error {
	return errdefs.InvalidInput("attach not implemented")
}

func (p *Provider) PortForward(ctx context.Context, namespace, pod string, port int32, stream io.ReadWriteCloser) error {
	p.mu.Lock()
	st, ok := p.pods[podKey(namespace, pod)]
	p.mu.Unlock()
	if !ok {
		return errdefs.NotFoundf("pod %s/%s not found", namespace, pod)
	}
	return p.guest.PortForward(ctx, st.IP, port, stream)
}

func (p *Provider) GetMetricsResource(ctx context.Context) ([]*dto.MetricFamily, error) {
	return nil, nil
}

func (p *Provider) GetStatsSummary(ctx context.Context) (*statsv1alpha1.Summary, error) {
	now := metav1.Now()
	return &statsv1alpha1.Summary{
		Node: statsv1alpha1.NodeStats{
			NodeName:  p.cfg.NodeName,
			StartTime: now,
		},
	}, nil
}

func boolPtr(b bool) *bool { return &b }
