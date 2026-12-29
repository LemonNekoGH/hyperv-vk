# hyperv-vk

A Kubernetes [Virtual Kubelet](https://virtual-kubelet.io/) provider that presents a Windows Hyper-V host as a Kubernetes Node and schedules each `kubernetes.io/os: windows` Pod 1:1 onto an isolated Generation 2 Windows desktop virtual machine.

Designed as the Windows counterpart to [`agoda-com/macOS-vz-kubelet`](https://github.com/agoda-com/macOS-vz-kubelet) for interactive desktop automation, GUI testing, and hardware-accelerated remote desktop Workspaces (including [`nekomeowww/rc`](https://github.com/nekomeowww/rc)).

## Architecture

- **1 Pod = 1 Hyper-V Generation 2 VM**: Each scheduled Pod creates a fast differencing VHDX backed by a read-only golden Windows template VHDX and tears down both the VM and differencing disk on Pod deletion.
- **Optional persistent data VHDX (`C:\home\agent`)**: Optionally attaches a secondary dynamic VHDX (named `<namespace>-<workspace>.vhdx` when `workspaces.rc.ayaka.io/workspace` is present, falling back to `<namespace>-<pod>.vhdx` or an explicit annotation name) that is formatted once when RAW and preserved across Pod deletion, suspension, and base OS template upgrades.
- **Out-of-band KVP networking**: Allocates a host-local IPv4 address on a dedicated Hyper-V virtual switch and injects `RC_VM_IP`, `RC_VM_GATEWAY`, `RC_VM_DNS`, `RC_VM_HOSTNAME`, and optional `RC_VM_DATA_DISK` / `RC_VM_DATA_MOUNT` via Hyper-V Key-Value Pair (KVP) Exchange.
- **Interactive Desktop Session 1 supervision**: Launches the Pod's main process (default `rc-kube.exe serve`) through Windows Task Scheduler (`-LogonType Interactive`, `-AtLogOn`, unlimited runtime, automatic restart) inside the auto-logged-in user's Interactive Session 1 so DWM/DXGI desktop capture and GUI child processes work natively and survive guest reboots.
- **Exact-argv Kubelet `exec`, `logs`, and `port-forward`**: Executes commands inside the guest over SSH via `rc-vm-exec.exe` using Base64-encoded JSON `argv` (avoiding shell quoting corruption) with TTY resize and exact exit-code propagation.
- **Optional Hyper-V GPU Partitioning (GPU-P)**: Automatically detects host partitionable GPUs (`Get-VMHostPartitionableGpu`), attaches `Add-VMGpuPartitionAdapter`, configures MMIO apertures + `GuestControlledCacheTypes` (write-combining), and dynamically syncs host `HostDriverStore`, vendor `nv*.dll`, and VC++ x64 runtime DLLs into new differencing VHDXs when missing.
- **Optional Hyper-V virtual TPM 2.0 (vTPM)**: When `--enable-tpm` (or Pod annotation `hyperv.rc.ayaka.io/tpm: "true"`) is enabled, attaches a local key protector (`Set-VMKeyProtector -NewLocalKeyProtector`) and enables a Gen2 virtual TPM 2.0 (`Enable-VMTPM`) so guest workloads can use `MS_PLATFORM_CRYPTO_PROVIDER` / CNG hardware-backed keys inside isolated VMs.
- **Startup reconciliation & health monitoring**: Reconciles persisted Pod states and host Hyper-V VMs against Kubernetes on startup, cleans up orphan VMs/VHDXs, and marks Pods `Failed` (`VMStopped`) if their underlying VM unexpectedly powers off.

## Node Labels & Taint

By default, `hyperv-vk` registers the node with:

- Labels:
  - `kubernetes.io/os=windows`
  - `kubernetes.io/arch=amd64`
  - `type=virtual-kubelet`
  - `virtual-kubelet.io/provider=hyperv`
  - `hyperv.rc.ayaka.io/gpu-partition=<auto|on|off>`
  - `hyperv.rc.ayaka.io/data-disk-mode=<off|auto|on>`
  - `hyperv.rc.ayaka.io/tpm=<true|false>`
  - `node.kubernetes.io/exclude-from-external-load-balancers=true`
- Taint:
  - `virtual-kubelet.io/provider=hyperv:NoSchedule`

## Pod Annotations

| Annotation | Values | Default | Description |
| --- | --- | --- | --- |
| `hyperv.rc.ayaka.io/gpu-partition` | `auto`, `on`, `off` | node `--gpu-partition` (`auto`) | Enable, require, or disable Hyper-V GPU-P for this Pod |
| `hyperv.rc.ayaka.io/gpu-instance-path` | Host GPU path | auto-detect | Explicit partitionable GPU instance path |
| `hyperv.rc.ayaka.io/gpu-low-mmio-gb` | integer `1`–`4` | `3` | `LowMemoryMappedIoSpace` in GB (`3` recommended for 12GB+ GPUs such as RTX 4070) |
| `hyperv.rc.ayaka.io/gpu-high-mmio-gb` | integer `1`–`64` | `32` | `HighMemoryMappedIoSpace` in GB (`32` recommended for 12GB+ GPUs; `8` can hang UEFI boot) |
| `hyperv.rc.ayaka.io/sync-gpu-drivers` | `true` / `false` | `true` | Offline sync of host `HostDriverStore` / `nv*.dll` / VC++ DLLs into fresh differencing VHDX |
| `hyperv.rc.ayaka.io/data-disk` | `on`, `off`, or explicit disk name | node `--data-disk-mode` (`off`) | Attach a persistent dynamic data VHDX mounted to `C:\home\agent` |
| `hyperv.rc.ayaka.io/data-disk-size-gb` | integer `1`–`4096` | node `--default-data-disk-gb` (`20`) | Maximum dynamic VHDX size in GB when creating a new data disk |
| `hyperv.rc.ayaka.io/tpm` | `true` / `false` (`on` / `off`) | node `--enable-tpm` (`false`) | Enable or disable Hyper-V virtual TPM 2.0 (vTPM) for this Pod |

### Persistent Data Disk Modes & Naming

Configure node-wide defaults with `--data-disks-dir` (default `C:\ProgramData\hyperv-vk\data`), `--data-disk-mode`, and `--default-data-disk-gb` (default `20`):

- `off` (default): backward-compatible ephemeral mode; only Pods with `hyperv.rc.ayaka.io/data-disk: "on"` or an explicit disk name attach a persistent data VHDX.
- `auto`: automatically attaches a persistent data VHDX to Pods carrying the `workspaces.rc.ayaka.io/workspace` label (unless opted out with `hyperv.rc.ayaka.io/data-disk: "off"`).
- `on`: attaches a persistent data VHDX to every Pod unless opted out with `hyperv.rc.ayaka.io/data-disk: "off"`.

Disk files are named `<namespace>-<workspace>.vhdx` when the `workspaces.rc.ayaka.io/workspace` label is set (so recreating a Workspace Pod reuses the same data disk), falling back to `<namespace>-<pod>.vhdx` or the explicit name provided in `hyperv.rc.ayaka.io/data-disk`. On Pod deletion, `hyperv-vk` stops the VM, detaches secondary disks, removes the VM, and deletes **only** the ephemeral OS differencing VHDX—persistent data VHDXs are never deleted automatically. Inside the guest, `rc-vm-net.ps1` initializes and formats only `RAW` uninitialized disks as GPT/NTFS and mounts existing disks directly to `C:\home\agent` without overwriting data.

## Build

```sh
make test
make vet
make build-windows
```

`make build-windows` outputs:
- `bin/hyperv-vk.exe` (host Virtual Kubelet provider; supports `--version`)
- `bin/rc-vm-exec.exe` (guest exact-argv helper staged into `C:\rc\bin\`)

Tagged releases (`v*`) are built automatically via GoReleaser (`.goreleaser.yml` and `.github/workflows/release.yml`), publishing a `windows/amd64` `.zip` archive (containing `hyperv-vk.exe`, `rc-vm-exec.exe`, `scripts/setup-hyperv-vk.ps1`, `scripts/enrich-template-vhdx.ps1`, and `scripts/swap-service.ps1`) along with `checksums.txt`.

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

By default, `setup-hyperv-vk.ps1` calls `scripts/enrich-template-vhdx.ps1 -InPlace` right before sealing the read-only template VHDX so every new differencing Pod inherits pre-installed verification tools (`ffmpeg`/`ffprobe` full build, Node.js LTS, PowerShell 7, `auv`, built-in `curl.exe`, VC++ 2015–2022 x64 DLLs) under `C:\rc\tools\...` + `C:\rc\bin` on `PATH` and popup-free sandbox policies (Firewall disabled across all profiles, Defender path exclusions, SmartScreen & Toast notifications disabled, UAC `EnableLUA=0`, `NoLockScreen`, `AutoAdminLogon`). Pass `-SkipVerificationTools` to build a minimal base VHDX.

### Offline / Incremental Golden VHDX Upgrades

To inject or upgrade verification tools and popup-free policies on an existing sealed template VHDX without re-running DISM + OOBE, run `scripts/enrich-template-vhdx.ps1` in an elevated PowerShell session:

```powershell
# Stages onto a copy, injects tools & offline registry policies, verifies no VM references the template,
# backs up the previous VHDX, and atomically promotes the new read-only template:
.\scripts\enrich-template-vhdx.ps1 `
  -TemplateVhdx 'C:\rc-vm\win11-ltsc-template.vhdx' `
  -PodsDir 'C:\rc-vm\pods'

# Or prepare the staging VHDX while live VMs are still running, then promote later:
.\scripts\enrich-template-vhdx.ps1 -TemplateVhdx 'C:\rc-vm\win11-ltsc-template.vhdx' -StagingOnly
.\scripts\enrich-template-vhdx.ps1 -TemplateVhdx 'C:\rc-vm\win11-ltsc-template.vhdx' -PodsDir 'C:\rc-vm\pods' -SwapFromStaging
```

## Security Notes

- Kubelet HTTPS defaults to `--client-auth=require-and-verify` (mTLS against `--ca`) and `--kubelet-auth=webhook` (Kubernetes `TokenReview`/`SubjectAccessReview`). Only use `--client-auth=none --kubelet-auth=none` in isolated local lab clusters.
- Restrict ACLs on `C:\ProgramData\hyperv-vk` (kubeconfig, TLS private keys, and guest SSH private key) to `SYSTEM` and `BUILTIN\Administrators`.
- Hyper-V GPU-P shares the host GPU across partitions and is intended for trusted single-tenant or development Workspaces rather than hostile multi-tenant isolation.

## Current Boundaries

- Single-container Pods only (first container entrypoint runs as the guest's Interactive Session 1 task).
- No Kubernetes CSI PVC, ConfigMap, or Secret volume mounts inside guest VMs; each Pod's root OS disk is an ephemeral differencing VHDX deleted on Pod removal (use optional persistent data VHDXs for durable `C:\home\agent` state).
- No CNI `NetworkPolicy` enforcement on guest VM traffic.
