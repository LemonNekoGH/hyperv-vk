package provider

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/LemonNekoGH/windows-hyperv-kubelet/internal/hyperv"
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

	// LabelGPUPartition advertises the node's default GPU-P mode.
	LabelGPUPartition = "hyperv.rc.ayaka.io/gpu-partition"
)

// Config holds validated runtime configuration for the Hyper-V Virtual Kubelet provider.
type Config struct {
	NodeName        string
	NodeIP          string
	ListenPort      int
	TemplateVHDX    string
	PodsDir         string
	VSwitch         string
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
		c.GPULowMMIOGB = 1
	}
	if c.GPUHighMMIOGB <= 0 {
		c.GPUHighMMIOGB = 8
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
	return nil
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
