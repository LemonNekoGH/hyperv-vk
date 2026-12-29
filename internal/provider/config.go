package provider

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/LemonNekoGH/hyperv-vk/internal/hyperv"
)

const (
	// AnnotationGPUPartition overrides node GPU-P mode per Pod ("auto", "on", "off").
	AnnotationGPUPartition = "hyperv.rc.ayaka.io/gpu-partition"
	// AnnotationGPUInstancePath overrides the target host partitionable GPU instance path.
	AnnotationGPUInstancePath = "hyperv.rc.ayaka.io/gpu-instance-path"
	// AnnotationGPULowMMIOGB overrides LowMemoryMappedIoSpace in GB (range 1..4).
	AnnotationGPULowMMIOGB = "hyperv.rc.ayaka.io/gpu-low-mmio-gb"
	// AnnotationGPUHighMMIOGB overrides HighMemoryMappedIoSpace in GB (range 1..64).
	AnnotationGPUHighMMIOGB = "hyperv.rc.ayaka.io/gpu-high-mmio-gb"
	// AnnotationSyncGPUDrivers overrides offline HostDriverStore/VC++ sync for new differencing VHDXs.
	AnnotationSyncGPUDrivers = "hyperv.rc.ayaka.io/sync-gpu-drivers"
	// AnnotationDataDisk enables/disables or names the persistent data VHDX ("on", "off", or explicit disk name).
	AnnotationDataDisk = "hyperv.rc.ayaka.io/data-disk"
	// AnnotationDataDiskSizeGB overrides the dynamic data VHDX maximum size in GB (range 1..4096).
	AnnotationDataDiskSizeGB = "hyperv.rc.ayaka.io/data-disk-size-gb"
	// AnnotationTPM overrides Hyper-V virtual TPM 2.0 (vTPM) enablement per Pod ("true"/"on" or "false"/"off").
	AnnotationTPM = "hyperv.rc.ayaka.io/tpm"

	// LabelGPUPartition advertises the node's default GPU-P mode.
	LabelGPUPartition = "hyperv.rc.ayaka.io/gpu-partition"
	// LabelDataDiskMode advertises the node's default persistent data disk mode.
	LabelDataDiskMode = "hyperv.rc.ayaka.io/data-disk-mode"
	// LabelTPM advertises whether Hyper-V vTPM 2.0 is enabled by default on this node.
	LabelTPM = "hyperv.rc.ayaka.io/tpm"
	// LabelWorkspace identifies the owning rc Workspace for stable data disk naming across Pod recreations.
	LabelWorkspace = "workspaces.rc.ayaka.io/workspace"
)

// Config holds validated runtime configuration for the Hyper-V Virtual Kubelet provider.
type Config struct {
	NodeName          string
	NodeIP            string
	ListenPort        int
	TemplateVHDX      string
	PodsDir           string
	DataDisksDir      string
	DataDiskMode      string
	DefaultDataDiskGB int
	VSwitch           string
	VMPrefix        string
	SSHUser         string
	SubnetPrefix    string
	GatewayIP       string
	DNSServerIP     string
	BaseIPOctet     int
	MaxIPOctet      int
	DefaultVCPUs    int
	MinMemoryGB     int
	DefaultMemoryGB int
	DefaultMaxMemGB int
	MaxVMMemoryGB   int
	CapacityCPU     int
	CapacityMemGB   int
	CapacityDiskGB  int
	CapacityPods    int
	GPUPartition    string
	GPUInstancePath string
	GPULowMMIOGB    int
	GPUHighMMIOGB   int
	SyncGPUDrivers  bool
	EnableTPM       bool
	GCOrphanVMs     bool
	SSHWaitTimeout  time.Duration
	HealthTimeout   time.Duration
	OSImageLabel    string
}

// WithDefaults fills unset numeric/string defaults while preserving explicit caller values.
func (c Config) WithDefaults() Config {
	if c.ListenPort <= 0 {
		c.ListenPort = 10251
	}
	if c.VMPrefix == "" {
		c.VMPrefix = "rc-pod-"
	}
	if c.SSHUser == "" {
		c.SSHUser = "agent"
	}
	if c.BaseIPOctet <= 0 {
		c.BaseIPOctet = 50
	}
	if c.MaxIPOctet <= 0 {
		c.MaxIPOctet = 200
	}
	if c.DefaultVCPUs <= 0 {
		c.DefaultVCPUs = 4
	}
	if c.MinMemoryGB <= 0 {
		c.MinMemoryGB = 2
	}
	if c.DefaultMemoryGB <= 0 {
		c.DefaultMemoryGB = 4
	}
	if c.DefaultMaxMemGB <= 0 {
		c.DefaultMaxMemGB = 6
	}
	if c.MaxVMMemoryGB <= 0 {
		c.MaxVMMemoryGB = 16
	}
	if c.CapacityCPU <= 0 {
		c.CapacityCPU = 8
	}
	if c.CapacityMemGB <= 0 {
		c.CapacityMemGB = 16
	}
	if c.CapacityDiskGB <= 0 {
		c.CapacityDiskGB = 120
	}
	if c.CapacityPods <= 0 {
		c.CapacityPods = 4
	}
	if c.GPUPartition == "" {
		c.GPUPartition = "auto"
	}
	if c.GPULowMMIOGB <= 0 {
		c.GPULowMMIOGB = 3
	}
	if c.GPUHighMMIOGB <= 0 {
		c.GPUHighMMIOGB = 32
	}
	if c.DataDiskMode == "" {
		c.DataDiskMode = "off"
	}
	if c.DefaultDataDiskGB <= 0 {
		c.DefaultDataDiskGB = 20
	}
	if c.SSHWaitTimeout <= 0 {
		c.SSHWaitTimeout = 4 * time.Minute
	}
	if c.HealthTimeout <= 0 {
		c.HealthTimeout = 45 * time.Second
	}
	if c.OSImageLabel == "" {
		c.OSImageLabel = "Windows 11 (Hyper-V VM)"
	}
	return c
}

// Validate checks required fields and bounds.
func (c Config) Validate() error {
	if strings.TrimSpace(c.NodeName) == "" {
		return fmt.Errorf("nodename is required")
	}
	if strings.TrimSpace(c.NodeIP) == "" {
		return fmt.Errorf("node-ip is required")
	}
	if strings.TrimSpace(c.TemplateVHDX) == "" {
		return fmt.Errorf("template-vhdx is required")
	}
	if strings.TrimSpace(c.PodsDir) == "" {
		return fmt.Errorf("pods-dir is required")
	}
	if strings.TrimSpace(c.VSwitch) == "" {
		return fmt.Errorf("vswitch is required")
	}
	if strings.TrimSpace(c.SubnetPrefix) == "" {
		return fmt.Errorf("subnet-prefix is required")
	}
	if c.BaseIPOctet < 2 || c.BaseIPOctet >= c.MaxIPOctet || c.MaxIPOctet > 254 {
		return fmt.Errorf("invalid IP octet range [%d, %d)", c.BaseIPOctet, c.MaxIPOctet)
	}
	if _, err := NormalizeGPUMode(c.GPUPartition); err != nil {
		return err
	}
	if c.GPULowMMIOGB < 1 || c.GPULowMMIOGB > 4 {
		return fmt.Errorf("gpu-low-mmio-gb=%d must be in [1, 4]", c.GPULowMMIOGB)
	}
	if c.GPUHighMMIOGB < 1 || c.GPUHighMMIOGB > 64 {
		return fmt.Errorf("gpu-high-mmio-gb=%d must be in [1, 64]", c.GPUHighMMIOGB)
	}
	dataDiskMode, err := NormalizeDataDiskMode(c.DataDiskMode)
	if err != nil {
		return err
	}
	if dataDiskMode != "off" && strings.TrimSpace(c.DataDisksDir) == "" {
		return fmt.Errorf("data-disks-dir is required when data-disk-mode=%s", dataDiskMode)
	}
	if c.DefaultDataDiskGB < 1 || c.DefaultDataDiskGB > 4096 {
		return fmt.Errorf("default-data-disk-gb=%d must be in [1, 4096]", c.DefaultDataDiskGB)
	}
	return nil
}

// NormalizeDataDiskMode normalizes node-level persistent data disk mode to "off", "auto", or "on".
func NormalizeDataDiskMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off", "false", "no", "0", "disabled":
		return "off", nil
	case "auto":
		return "auto", nil
	case "on", "true", "yes", "1", "enabled":
		return "on", nil
	default:
		return "", fmt.Errorf("unsupported data-disk-mode %q (expected off, auto, or on)", raw)
	}
}

// NormalizeGPUMode normalizes CLI/annotation GPU-P mode values to "auto", "on", or "off".
func NormalizeGPUMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto", nil
	case "on", "true", "yes", "1", "enabled":
		return "on", nil
	case "off", "false", "no", "0", "disabled":
		return "off", nil
	default:
		return "", fmt.Errorf("unsupported gpu-partition mode %q (expected auto, on, or off)", raw)
	}
}

// ResolveTPMConfig resolves effective Hyper-V vTPM enablement from node defaults and Pod annotations.
func (c Config) ResolveTPMConfig(pod *corev1.Pod) (bool, error) {
	enabled := c.EnableTPM
	if pod == nil || len(pod.Annotations) == 0 {
		return enabled, nil
	}
	if v, ok := pod.Annotations[AnnotationTPM]; ok && strings.TrimSpace(v) != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "on", "true", "yes", "1", "enabled":
			return true, nil
		case "off", "false", "no", "0", "disabled":
			return false, nil
		default:
			return false, fmt.Errorf("annotation %s=%q must be a boolean (true/on or false/off)", AnnotationTPM, v)
		}
	}
	return enabled, nil
}

// ResolveGPUConfig resolves effective GPU-P settings from node defaults and Pod annotations.
func (c Config) ResolveGPUConfig(pod *corev1.Pod) (hyperv.GPUConfig, error) {
	mode, err := NormalizeGPUMode(c.GPUPartition)
	if err != nil {
		return hyperv.GPUConfig{}, err
	}
	cfg := hyperv.GPUConfig{
		Mode:         mode,
		InstancePath: strings.TrimSpace(c.GPUInstancePath),
		LowMMIOGB:    c.GPULowMMIOGB,
		HighMMIOGB:   c.GPUHighMMIOGB,
		SyncDrivers:  c.SyncGPUDrivers,
	}
	if pod == nil || len(pod.Annotations) == 0 {
		return cfg, nil
	}

	if v, ok := pod.Annotations[AnnotationGPUPartition]; ok && strings.TrimSpace(v) != "" {
		m, err := NormalizeGPUMode(v)
		if err != nil {
			return hyperv.GPUConfig{}, fmt.Errorf("annotation %s: %w", AnnotationGPUPartition, err)
		}
		cfg.Mode = m
	}
	if v, ok := pod.Annotations[AnnotationGPUInstancePath]; ok && strings.TrimSpace(v) != "" {
		cfg.InstancePath = strings.TrimSpace(v)
	}
	if v, ok := pod.Annotations[AnnotationGPULowMMIOGB]; ok && strings.TrimSpace(v) != "" {
		gb, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || gb < 1 || gb > 4 {
			return hyperv.GPUConfig{}, fmt.Errorf("annotation %s=%q must be an integer in [1, 4]", AnnotationGPULowMMIOGB, v)
		}
		cfg.LowMMIOGB = gb
	}
	if v, ok := pod.Annotations[AnnotationGPUHighMMIOGB]; ok && strings.TrimSpace(v) != "" {
		gb, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || gb < 1 || gb > 64 {
			return hyperv.GPUConfig{}, fmt.Errorf("annotation %s=%q must be an integer in [1, 64]", AnnotationGPUHighMMIOGB, v)
		}
		cfg.HighMMIOGB = gb
	}
	if v, ok := pod.Annotations[AnnotationSyncGPUDrivers]; ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return hyperv.GPUConfig{}, fmt.Errorf("annotation %s=%q must be a boolean", AnnotationSyncGPUDrivers, v)
		}
		cfg.SyncDrivers = b
	}
	return cfg, nil
}

// ResolveDataDiskConfig resolves effective persistent data VHDX settings from node defaults,
// Pod annotations, and rc Workspace labels.
func (c Config) ResolveDataDiskConfig(pod *corev1.Pod) (hyperv.DataDiskConfig, error) {
	nodeMode, err := NormalizeDataDiskMode(c.DataDiskMode)
	if err != nil {
		return hyperv.DataDiskConfig{}, err
	}

	sizeGB := c.DefaultDataDiskGB
	if sizeGB <= 0 {
		sizeGB = 20
	}

	var rawAnn string
	var wsName string
	if pod != nil {
		if v, ok := pod.Annotations[AnnotationDataDiskSizeGB]; ok && strings.TrimSpace(v) != "" {
			gb, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || gb < 1 || gb > 4096 {
				return hyperv.DataDiskConfig{}, fmt.Errorf("annotation %s=%q must be an integer in [1, 4096]", AnnotationDataDiskSizeGB, v)
			}
			sizeGB = gb
		}
		rawAnn = strings.TrimSpace(pod.Annotations[AnnotationDataDisk])
		wsName = strings.TrimSpace(pod.Labels[LabelWorkspace])
	}

	enabled := false
	explicitName := ""
	if rawAnn != "" {
		switch strings.ToLower(rawAnn) {
		case "off", "false", "no", "0", "disabled":
			enabled = false
		case "on", "true", "yes", "1", "enabled":
			enabled = true
		default:
			enabled = true
			explicitName = rawAnn
		}
	} else {
		switch nodeMode {
		case "on":
			enabled = true
		case "auto":
			enabled = wsName != ""
		case "off":
			enabled = false
		}
	}

	if !enabled {
		return hyperv.DataDiskConfig{Enabled: false}, nil
	}

	if strings.TrimSpace(c.DataDisksDir) == "" {
		return hyperv.DataDiskConfig{}, fmt.Errorf("data-disks-dir must be configured when persistent data disk is enabled")
	}

	diskName := explicitName
	if diskName != "" {
		if len(diskName) > 5 && strings.EqualFold(diskName[len(diskName)-5:], ".vhdx") {
			diskName = diskName[:len(diskName)-5]
		}
	} else {
		ns := "default"
		podName := ""
		if pod != nil {
			if strings.TrimSpace(pod.Namespace) != "" {
				ns = strings.TrimSpace(pod.Namespace)
			}
			podName = strings.TrimSpace(pod.Name)
		}
		if wsName != "" {
			diskName = ns + "-" + wsName
		} else {
			diskName = ns + "-" + podName
		}
	}

	if err := validateDataDiskName(diskName); err != nil {
		return hyperv.DataDiskConfig{}, fmt.Errorf("invalid data disk name %q: %w", diskName, err)
	}

	sshUser := strings.TrimSpace(c.SSHUser)
	if sshUser == "" {
		sshUser = "agent"
	}

	return hyperv.DataDiskConfig{
		Enabled:   true,
		Path:      joinHostPath(c.DataDisksDir, diskName+".vhdx"),
		SizeGB:    sizeGB,
		MountPath: `C:\home\` + sshUser,
	}, nil
}

func validateDataDiskName(name string) error {
	if name == "" {
		return fmt.Errorf("name must not be empty")
	}
	if strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return fmt.Errorf("name must not start with '.' or contain '..'")
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		ok := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.'
		if !ok {
			return fmt.Errorf("contains disallowed character %q", ch)
		}
	}
	return nil
}

func joinHostPath(dir, file string) string {
	dir = strings.TrimSpace(dir)
	if strings.Contains(dir, `\`) {
		return strings.TrimRight(dir, `\`) + `\` + file
	}
	return filepath.Join(dir, file)
}
