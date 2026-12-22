package guest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	"golang.org/x/crypto/ssh"
	k8sexec "k8s.io/client-go/util/exec"
)

// Client talks to Windows guest VMs over SSH and direct TCP port-forwarding.
type Client struct {
	user            string
	signer          ssh.Signer
	hostKeyCallback ssh.HostKeyCallback
}

// Option customizes a guest SSH Client.
type Option func(*Client)

// WithHostKeyCallback configures SSH host key verification for guest VMs.
func WithHostKeyCallback(cb ssh.HostKeyCallback) Option {
	return func(c *Client) {
		if cb != nil {
			c.hostKeyCallback = cb
		}
	}
}

// NewClientFromKeyFile reads an OpenSSH private key and returns a guest Client.
func NewClientFromKeyFile(user, keyPath string, opts ...Option) (*Client, error) {
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read ssh key %s: %w", keyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("parse ssh key %s: %w", keyPath, err)
	}
	return NewClient(user, signer, opts...), nil
}

// NewClient creates a guest SSH Client using the given signer.
func NewClient(user string, signer ssh.Signer, opts ...Option) *Client {
	if user == "" {
		user = "agent"
	}
	c := &Client{
		user:            user,
		signer:          signer,
		hostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func (c *Client) dialSSH(ctx context.Context, ip string) (*ssh.Client, error) {
	addr := net.JoinHostPort(ip, "22")
	d := net.Dialer{Timeout: 5 * time.Second}
	rawConn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User:            c.user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(c.signer)},
		HostKeyCallback: c.hostKeyCallback,
		Timeout:         10 * time.Second,
	}
	conn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, cfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return ssh.NewClient(conn, chans, reqs), nil
}

// WaitForSSH polls port 22 until the guest accepts SSH authentication or timeout expires.
func (c *Client) WaitForSSH(ctx context.Context, ip string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cl, err := c.dialSSH(ctx, ip)
		if err == nil {
			_ = cl.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for SSH on %s: last err: %w", ip, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// EncodeArgv encodes an exact argv slice as Base64 JSON for rc-vm-exec.exe.
func EncodeArgv(argv []string) (string, error) {
	raw, err := json.Marshal(argv)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// BuildInteractiveTaskScript builds the PowerShell script that registers and starts
// an Interactive Session 1 Scheduled Task with AtLogOn and automatic restart recovery.
func BuildInteractiveTaskScript(sshUser, taskName, b64Argv, logPath string) string {
	if sshUser == "" {
		sshUser = "agent"
	}
	if taskName == "" {
		taskName = "rc-kube-serve"
	}
	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$sshUser = '%s'
$taskName = '%s'
# Wait up to 30s for AutoAdminLogon interactive desktop Session 1 (explorer.exe) to come up
for ($i = 0; $i -lt 30; $i++) {
  if (Get-Process explorer -ErrorAction SilentlyContinue) { break }
  Start-Sleep -Seconds 1
}
New-Item -ItemType Directory -Force -Path 'C:\rc\bootstrap','C:\rc\logs','C:\home\agent\.rc\processes','C:\run\rc' | Out-Null
$cmdScript = @'
$ErrorActionPreference = 'Continue'
$env:PATH = "C:\rc\bin;" + $env:PATH
New-Item -ItemType Directory -Force -Path 'C:\rc\logs','C:\home\agent\.rc\processes','C:\run\rc' | Out-Null
& C:\rc\bin\rc-vm-exec.exe '%s' *>> '%s'
exit $LASTEXITCODE
'@
Set-Content -Path 'C:\rc\bootstrap\run-container.ps1' -Value $cmdScript -Encoding UTF8
Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
$act = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument '-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File C:\rc\bootstrap\run-container.ps1'
$trg = New-ScheduledTaskTrigger -AtLogOn -User $sshUser
$pri = New-ScheduledTaskPrincipal -UserId $sshUser -LogonType Interactive -RunLevel Highest
$set = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskName $taskName -Action $act -Trigger $trg -Principal $pri -Settings $set -Force | Out-Null
Start-ScheduledTask -TaskName $taskName
Write-Host 'TASK_STARTED_OK'
`, escapePS(sshUser), escapePS(taskName), escapePS(b64Argv), escapePS(logPath))
}

// StartInteractiveTask registers and launches the container entrypoint inside the
// guest user's Interactive Desktop Session 1 via Task Scheduler.
func (c *Client) StartInteractiveTask(ctx context.Context, ip, taskName, logPath string, argv []string) error {
	b64, err := EncodeArgv(argv)
	if err != nil {
		return err
	}
	cl, err := c.dialSSH(ctx, ip)
	if err != nil {
		return err
	}
	defer cl.Close()

	sess, err := cl.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	ps := BuildInteractiveTaskScript(c.user, taskName, b64, logPath)
	encPS := encodeUTF16LEBase64(ps)

	out, err := sess.CombinedOutput("powershell.exe -NoProfile -EncodedCommand " + encPS)
	if err != nil {
		return fmt.Errorf("start interactive task %v failed: %w (out: %s)", argv, err, string(out))
	}
	log.Printf("[Guest %s] interactive task %s started: %s", ip, taskName, bytes.TrimSpace(out))
	return nil
}

// RunOutput executes argv via rc-vm-exec.exe and returns combined output.
func (c *Client) RunOutput(ctx context.Context, ip string, argv []string) ([]byte, error) {
	b64, err := EncodeArgv(argv)
	if err != nil {
		return nil, err
	}
	cl, err := c.dialSSH(ctx, ip)
	if err != nil {
		return nil, err
	}
	defer cl.Close()

	sess, err := cl.NewSession()
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	return sess.CombinedOutput(`C:\rc\bin\rc-vm-exec.exe ` + b64)
}

// WaitForHealth polls healthCmd in the guest until it exits 0 or timeout expires.
func (c *Client) WaitForHealth(ctx context.Context, ip string, healthCmd []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		out, err := c.RunOutput(ctx, ip, healthCmd)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("guest health check %v failed: %w (out: %s)", healthCmd, err, string(out))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

// Exec runs argv inside the guest with full stdin/stdout/stderr and optional PTY resize.
func (c *Client) Exec(ctx context.Context, ip string, argv []string, attach api.AttachIO) error {
	b64, err := EncodeArgv(argv)
	if err != nil {
		return err
	}
	cl, err := c.dialSSH(ctx, ip)
	if err != nil {
		return err
	}
	defer cl.Close()

	sess, err := cl.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	if attach.TTY() {
		modes := ssh.TerminalModes{
			ssh.ECHO:          1,
			ssh.TTY_OP_ISPEED: 14400,
			ssh.TTY_OP_OSPEED: 14400,
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, modes); err != nil {
			log.Printf("[Guest %s] RequestPty warning: %v", ip, err)
		}
		go func() {
			for sz := range attach.Resize() {
				_ = sess.WindowChange(int(sz.Height), int(sz.Width))
			}
		}()
	}

	if attach.Stdout() != nil {
		sess.Stdout = attach.Stdout()
	}
	if attach.Stderr() != nil && !attach.TTY() {
		sess.Stderr = attach.Stderr()
	}

	if attach.Stdin() != nil {
		stdinPipe, err := sess.StdinPipe()
		if err != nil {
			return err
		}
		go func() {
			_, _ = io.Copy(stdinPipe, attach.Stdin())
			_ = stdinPipe.Close()
		}()
	}

	stopCancel := context.AfterFunc(ctx, func() {
		_ = sess.Close()
	})
	defer stopCancel()

	err = sess.Run(`C:\rc\bin\rc-vm-exec.exe ` + b64)
	if err != nil {
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) {
			return k8sexec.CodeExitError{
				Err:  err,
				Code: exitErr.ExitStatus(),
			}
		}
		return err
	}
	return nil
}

// PortForward bridges a Kubernetes port-forward stream directly to a TCP port on the guest VM.
func (c *Client) PortForward(ctx context.Context, ip string, port int32, stream io.ReadWriteCloser) error {
	defer stream.Close()
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, fmt.Sprintf("%d", port)))
	if err != nil {
		return err
	}
	defer conn.Close()

	errCh := make(chan error, 2)
	go func() {
		_, e := io.Copy(conn, stream)
		errCh <- e
	}()
	go func() {
		_, e := io.Copy(stream, conn)
		errCh <- e
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

func encodeUTF16LEBase64(s string) string {
	u16 := make([]byte, 0, len(s)*2)
	for _, r := range s {
		u16 = append(u16, byte(r), byte(r>>8))
	}
	return base64.StdEncoding.EncodeToString(u16)
}

func escapePS(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}
