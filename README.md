# windows-hyperv-kubelet (`hyperv-vk`)

A Kubernetes [Virtual Kubelet](https://virtual-kubelet.io/) provider that presents a Windows Hyper-V host as a Kubernetes Node and schedules each `kubernetes.io/os: windows` Pod 1:1 onto an isolated Generation 2 Windows desktop virtual machine.

Designed as the Windows counterpart to [`agoda-com/macOS-vz-kubelet`](https://github.com/agoda-com/macOS-vz-kubelet) for interactive desktop automation, GUI testing, and hardware-accelerated remote desktop Workspaces (including [`nekomeowww/rc`](https://github.com/nekomeowww/rc)).

## Architecture

- **1 Pod = 1 Hyper-V Generation 2 VM**: Each scheduled Pod creates a fast differencing VHDX backed by a read-only golden Windows template VHDX and tears down both the VM and differencing disk on Pod deletion.
- **Out-of-band KVP networking**: Allocates a host-local IPv4 address on a dedicated Hyper-V virtual switch and injects `RC_VM_IP`, `RC_VM_GATEWAY`, `RC_VM_DNS`, and `RC_VM_HOSTNAME` via Hyper-V Key-Value Pair (KVP) Exchange.
- **Interactive Desktop Session 1 supervision**: Launches the Pod's main process (default `rc-kube.exe serve`) through Windows Task Scheduler (`-LogonType Interactive`, `-AtLogOn`, unlimited runtime, automatic restart) inside the auto-logged-in user's Interactive Session 1 so DWM/DXGI desktop capture and GUI child processes work natively and survive guest reboots.
- **Exact-argv Kubelet `exec`, `logs`, and `port-forward`**: Executes commands inside the guest over SSH via `rc-vm-exec.exe` using Base64-encoded JSON `argv` (avoiding shell quoting corruption) with TTY resize and exact exit-code propagation.
- **Optional Hyper-V GPU Partitioning (GPU-P)**: Automatically detects host partitionable GPUs (`Get-VMHostPartitionableGpu`), attaches `Add-VMGpuPartitionAdapter`, configures MMIO apertures + `GuestControlledCacheTypes` (write-combining), and dynamically syncs host `HostDriverStore`, vendor `nv*.dll`, and VC++ x64 runtime DLLs into new differencing VHDXs when missing.
- **Startup reconciliation & health monitoring**: Reconciles persisted Pod states and host Hyper-V VMs against Kubernetes on startup, cleans up orphan VMs/VHDXs, and marks Pods `Failed` (`VMStopped`) if their underlying VM unexpectedly powers off.

## Node Labels & Taint

By default, `hyperv-vk` registers the node with:

- Labels:
  - `kubernetes.io/os=windows`
  - `kubernetes.io/arch=amd64`
  - `type=virtual-kubelet`
  - `virtual-kubelet.io/provider=hyperv`
  - `hyperv.rc.ayaka.io/gpu-partition=<auto|on|off>`
  - `node.kubernetes.io/exclude-from-external-load-balancers=true`
- Taint:
  - `virtual-kubelet.io/provider=hyperv:NoSchedule`

## Pod Annotations

| Annotation | Values | Default | Description |
| --- | --- | --- | --- |
| `hyperv.rc.ayaka.io/gpu-partition` | `auto`, `on`, `off` | node `--gpu-partition` (`auto`) | Enable, require, or disable Hyper-V GPU-P for this Pod |
| `hyperv.rc.ayaka.io/gpu-instance-path` | Host GPU path | auto-detect | Explicit partitionable GPU instance path |
| `hyperv.rc.ayaka.io/gpu-low-mmio-gb` | integer `1`–`4` | `1` | `LowMemoryMappedIoSpace` in GB |
| `hyperv.rc.ayaka.io/gpu-high-mmio-gb` | integer `1`–`64` | `8` | `HighMemoryMappedIoSpace` in GB |
| `hyperv.rc.ayaka.io/sync-gpu-drivers` | `true` / `false` | `true` | Offline sync of host `HostDriverStore` / `nv*.dll` / VC++ DLLs into fresh differencing VHDX |

## Build

```sh
make test
make vet
make build-windows
```

`make build-windows` outputs:
- `bin/hyperv-vk.exe` (host Virtual Kubelet provider)
- `bin/rc-vm-exec.exe` (guest exact-argv helper staged into `C:\rc\bin\`)

## Host Provisioning (Windows Hyper-V)

Run an elevated PowerShell session on the Hyper-V host with your Windows ISO, `OpenSSH-Win64.zip`, `WinSW-x64.exe`, SSH keypair, node kubeconfig, and TLS PKI staged under `C:\ProgramData\hyperv-vk`:

```powershell
.\scripts\setup-hyperv-vk.ps1 `
  -NodeName "<node-name>" `
  -NodeIP "<host-vswitch-ip>" `
  -VSwitch "<vswitch-name>" `
  -SubnetPrefix "<ipv4-prefix>" `
  -GatewayIP "<gateway-ip>" `
  -DnsIP "<dns-ip>"
```

## Security Notes

- Kubelet HTTPS defaults to `--client-auth=require-and-verify` (mTLS against `--ca`) and `--kubelet-auth=webhook` (Kubernetes `TokenReview`/`SubjectAccessReview`). Only use `--client-auth=none --kubelet-auth=none` in isolated local lab clusters.
- Restrict ACLs on `C:\ProgramData\hyperv-vk` (kubeconfig, TLS private keys, and guest SSH private key) to `SYSTEM` and `BUILTIN\Administrators`.
- Hyper-V GPU-P shares the host GPU across partitions and is intended for trusted single-tenant or development Workspaces rather than hostile multi-tenant isolation.

## Current Boundaries

- Single-container Pods only (first container entrypoint runs as the guest's Interactive Session 1 task).
- No Kubernetes CSI PVC, ConfigMap, or Secret volume mounts inside guest VMs; each Pod's root disk is an ephemeral differencing VHDX deleted on Pod removal.
- No CNI `NetworkPolicy` enforcement on guest VM traffic.
