package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/node"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	"github.com/virtual-kubelet/virtual-kubelet/node/nodeutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/LemonNekoGH/hyperv-vk/internal/guest"
	"github.com/LemonNekoGH/hyperv-vk/internal/hyperv"
	"github.com/LemonNekoGH/hyperv-vk/internal/provider"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	defaultNode := defaultNodeName()

	var cfg provider.Config
	var showVersion bool
	var kubeconfigPath string
	var certPath, keyPath, caPath string
	var sshKeyPath string
	var clientAuthMode string
	var kubeletAuthMode string
	var taintKey, taintValue string
	var monitorInterval time.Duration

	flag.StringVar(&cfg.NodeName, "nodename", defaultNode, "Kubernetes node name")
	flag.StringVar(&cfg.NodeIP, "node-ip", "10.240.0.1", "Node InternalIP reachable by apiserver")
	flag.IntVar(&cfg.ListenPort, "port", 10251, "Kubelet HTTPS listen port")
	flag.StringVar(&kubeconfigPath, "kubeconfig", `C:\ProgramData\hyperv-vk\kubeconfig.yaml`, "Path to node kubeconfig")
	flag.StringVar(&certPath, "cert", `C:\ProgramData\hyperv-vk\pki\kubelet.crt`, "Path to kubelet TLS server cert")
	flag.StringVar(&keyPath, "key", `C:\ProgramData\hyperv-vk\pki\kubelet.key`, "Path to kubelet TLS server key")
	flag.StringVar(&caPath, "ca", `C:\ProgramData\hyperv-vk\pki\ca.crt`, "Path to cluster CA cert for client TLS verification")
	flag.StringVar(&clientAuthMode, "client-auth", "require-and-verify", "Kubelet TLS client auth mode: require-and-verify, verify-if-given, or none")
	flag.StringVar(&kubeletAuthMode, "kubelet-auth", "webhook", "Kubelet HTTP authz mode: webhook or none")

	flag.StringVar(&cfg.TemplateVHDX, "template-vhdx", `C:\ProgramData\hyperv-vk\templates\win11-base.vhdx`, "Read-only base Windows template VHDX")
	flag.StringVar(&cfg.PodsDir, "pods-dir", `C:\ProgramData\hyperv-vk\pods`, "Directory for per-pod differencing VHDX and state")
	flag.StringVar(&cfg.DataDisksDir, "data-disks-dir", `C:\ProgramData\hyperv-vk\data`, "Directory for persistent per-workspace data VHDX files")
	flag.StringVar(&cfg.DataDiskMode, "data-disk-mode", "off", "Persistent data disk mode: off, auto, or on")
	flag.IntVar(&cfg.DefaultDataDiskGB, "default-data-disk-gb", 20, "Default dynamic size in GB for newly created persistent data VHDX files")
	flag.StringVar(&cfg.VSwitch, "vswitch", "hyperv-vk-vswitch", "Hyper-V virtual switch name")
	flag.StringVar(&cfg.VMPrefix, "vm-prefix", "rc-pod-", "Prefix for Hyper-V VM names managed by this provider")
	flag.StringVar(&sshKeyPath, "ssh-key", `C:\ProgramData\hyperv-vk\ssh\guest_ed25519`, "SSH private key for guest agent user")
	flag.StringVar(&cfg.SSHUser, "ssh-user", "agent", "SSH username inside guest VM")
	flag.StringVar(&cfg.SubnetPrefix, "subnet-prefix", "10.240.0", "IPv4 /24 prefix on vswitch")
	flag.StringVar(&cfg.GatewayIP, "gateway-ip", "10.240.0.1", "Gateway IP on vswitch")
	flag.StringVar(&cfg.DNSServerIP, "dns-ip", "10.240.0.2", "DNS server IP for guest VM")
	flag.IntVar(&cfg.BaseIPOctet, "base-ip-octet", 50, "Starting host octet for VM IPs")
	flag.IntVar(&cfg.MaxIPOctet, "max-ip-octet", 200, "Exclusive upper host octet for VM IPs")

	flag.IntVar(&cfg.DefaultVCPUs, "vcpus", 4, "Default VM vCPU count")
	flag.IntVar(&cfg.MinMemoryGB, "min-memory-gb", 2, "Minimum VM dynamic memory in GB")
	flag.IntVar(&cfg.DefaultMemoryGB, "memory-gb", 4, "Default VM startup memory in GB")
	flag.IntVar(&cfg.DefaultMaxMemGB, "max-memory-gb", 6, "Default VM max dynamic memory in GB")
	flag.IntVar(&cfg.MaxVMMemoryGB, "max-vm-memory-gb", 16, "Hard ceiling for per-VM memory requests/limits in GB")
	flag.IntVar(&cfg.CapacityCPU, "capacity-cpu", 8, "Advertised Node CPU capacity")
	flag.IntVar(&cfg.CapacityMemGB, "capacity-memory-gb", 16, "Advertised Node memory capacity in GB")
	flag.IntVar(&cfg.CapacityDiskGB, "capacity-storage-gb", 120, "Advertised Node ephemeral storage capacity in GB")
	flag.IntVar(&cfg.CapacityPods, "capacity-pods", 4, "Advertised Node max Pods capacity")

	flag.StringVar(&cfg.GPUPartition, "gpu-partition", "auto", "Hyper-V GPU-P mode: auto, on, or off")
	flag.StringVar(&cfg.GPUInstancePath, "gpu-instance-path", "", "Optional explicit Hyper-V partitionable GPU instance path")
	flag.IntVar(&cfg.GPULowMMIOGB, "gpu-low-mmio-gb", 3, "LowMemoryMappedIoSpace in GB when GPU-P is enabled (3GB recommended for 12GB+ GPUs)")
	flag.IntVar(&cfg.GPUHighMMIOGB, "gpu-high-mmio-gb", 32, "HighMemoryMappedIoSpace in GB when GPU-P is enabled (32GB recommended for 12GB+ GPUs; 8GB can hang UEFI boot)")
	flag.BoolVar(&cfg.SyncGPUDrivers, "sync-gpu-drivers", true, "Sync host GPU HostDriverStore, nv*.dll, and VC++ runtime DLLs into new pod VHDX when missing")
	flag.BoolVar(&cfg.EnableTPM, "enable-tpm", false, "Enable Hyper-V virtual TPM 2.0 (vTPM) for Generation 2 VMs by default")
	flag.BoolVar(&cfg.GCOrphanVMs, "gc-orphan-vms", true, "Clean up orphan Hyper-V VMs and differencing VHDXs on startup reconciliation")
	flag.DurationVar(&monitorInterval, "vm-monitor-interval", 30*time.Second, "Interval for checking Hyper-V VM health (0 disables)")

	flag.BoolVar(&showVersion, "version", false, "Print version information and exit")
	flag.StringVar(&taintKey, "taint-key", "virtual-kubelet.io/provider", "Node taint key")
	flag.StringVar(&taintValue, "taint-value", "hyperv", "Node taint value")
	flag.Parse()

	if showVersion {
		fmt.Printf("hyperv-vk %s (commit=%s, date=%s)\n", version, commit, date)
		return
	}

	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}

	clientAuth, err := parseClientAuthMode(clientAuthMode, caPath)
	if err != nil {
		log.Fatalf("invalid --client-auth: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	client, err := nodeutil.ClientsetFromEnv(kubeconfigPath)
	if err != nil {
		log.Fatalf("init k8s client: %v", err)
	}

	tlsCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		log.Fatalf("load TLS keypair: %v", err)
	}

	guestClient, err := guest.NewClientFromKeyFile(cfg.SSHUser, sshKeyPath)
	if err != nil {
		log.Fatalf("init guest ssh client: %v", err)
	}
	vmManager := hyperv.NewManager(nil)

	var prov *provider.Provider
	n, err := nodeutil.NewNode(
		cfg.NodeName,
		func(pc nodeutil.ProviderConfig) (nodeutil.Provider, node.NodeProvider, error) {
			p, err := provider.New(cfg, vmManager, guestClient)
			if err != nil {
				return nil, nil, err
			}
			p.ConfigureNode(pc.Node)
			prov = p
			return p, nil, nil
		},
		nodeutil.WithClient(client),
		func(nc *nodeutil.NodeConfig) error {
			if taintKey != "" {
				nc.NodeSpec.Spec.Taints = append(nc.NodeSpec.Spec.Taints, corev1.Taint{
					Key:    taintKey,
					Value:  taintValue,
					Effect: corev1.TaintEffectNoSchedule,
				})
			}
			nc.NodeSpec.Status.NodeInfo.KubeletVersion = "v1.35.6-vk-hyperv"
			return nil
		},
		nodeutil.WithTLSConfig(
			func(tc *tls.Config) error {
				tc.Certificates = []tls.Certificate{tlsCert}
				tc.ClientAuth = clientAuth
				tc.MinVersion = tls.VersionTLS12
				return nil
			},
			func(tc *tls.Config) error {
				if caPath == "" || clientAuth == tls.NoClientCert {
					return nil
				}
				return nodeutil.WithCAFromPath(caPath)(tc)
			},
		),
		func(nc *nodeutil.NodeConfig) error {
			mux := http.NewServeMux()
			nc.Handler = mux
			if err := nodeutil.AttachProviderRoutes(mux)(nc); err != nil {
				return err
			}
			auth, err := buildKubeletAuth(kubeletAuthMode, client, cfg.NodeName)
			if err != nil {
				return err
			}
			nc.Handler = api.InstrumentHandler(nodeutil.WithAuth(auth, nc.Handler))
			return nil
		},
		func(nc *nodeutil.NodeConfig) error {
			nc.InformerResyncPeriod = time.Minute
			nc.NumWorkers = 4
			nc.HTTPListenAddr = fmt.Sprintf(":%d", cfg.ListenPort)
			return nil
		},
	)
	if err != nil {
		log.Fatalf("create virtual-kubelet node: %v", err)
	}

	if prov != nil {
		podList, listErr := client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
			FieldSelector: "spec.nodeName=" + cfg.NodeName,
		})
		if listErr != nil {
			log.Printf("[Reconcile] warning: failed to list node pods at startup: %v", listErr)
		} else {
			active := make([]*corev1.Pod, 0, len(podList.Items))
			for i := range podList.Items {
				active = append(active, &podList.Items[i])
			}
			if recErr := prov.Reconcile(ctx, active); recErr != nil {
				log.Printf("[Reconcile] warning: startup reconciliation failed: %v", recErr)
			}
		}
		if monitorInterval > 0 {
			go prov.MonitorVMs(ctx, monitorInterval)
		}
	}

	log.Printf(
		"Starting hyperv-vk version=%s node=%s ip=%s port=%d template=%s tpm=%v gpu-p=%s mmio=%dGB/%dGB sync-drivers=%v data-disk=%s data-dir=%s default-data-gb=%d client-auth=%s kubelet-auth=%s",
		version, cfg.NodeName, cfg.NodeIP, cfg.ListenPort, cfg.TemplateVHDX,
		cfg.EnableTPM, cfg.GPUPartition, cfg.GPULowMMIOGB, cfg.GPUHighMMIOGB, cfg.SyncGPUDrivers,
		cfg.DataDiskMode, cfg.DataDisksDir, cfg.DefaultDataDiskGB,
		clientAuthMode, kubeletAuthMode,
	)

	errCh := make(chan error, 1)
	go func() {
		errCh <- n.Run(ctx)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Fatalf("node run failed: %v", err)
		}
	case <-ctx.Done():
		log.Printf("Shutting down hyperv-vk")
	}
}

func defaultNodeName() string {
	h, err := os.Hostname()
	if err != nil || strings.TrimSpace(h) == "" {
		return "hyperv-vk-node"
	}
	return strings.ToLower(strings.TrimSpace(h)) + "-hyperv"
}

func parseClientAuthMode(mode, caPath string) (tls.ClientAuthType, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "require-and-verify":
		if strings.TrimSpace(caPath) == "" {
			return tls.NoClientCert, fmt.Errorf("client-auth=require-and-verify requires --ca")
		}
		return tls.RequireAndVerifyClientCert, nil
	case "verify-if-given":
		if strings.TrimSpace(caPath) == "" {
			return tls.NoClientCert, fmt.Errorf("client-auth=verify-if-given requires --ca")
		}
		return tls.VerifyClientCertIfGiven, nil
	case "none":
		return tls.NoClientCert, nil
	default:
		return tls.NoClientCert, fmt.Errorf("unsupported client-auth mode %q (expected require-and-verify, verify-if-given, or none)", mode)
	}
}

func buildKubeletAuth(mode string, client kubernetes.Interface, nodeName string) (nodeutil.Auth, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "webhook":
		auth, err := nodeutil.WebhookAuth(client, nodeName)
		if err != nil {
			return nil, fmt.Errorf("init webhook auth: %w", err)
		}
		return nodeutil.InstrumentAuth(auth), nil
	case "none":
		return nodeutil.NoAuth(), nil
	default:
		return nil, fmt.Errorf("unsupported kubelet-auth mode %q (expected webhook or none)", mode)
	}
}
