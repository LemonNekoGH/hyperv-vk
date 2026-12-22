package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: rc-vm-exec [--detach <logpath>] <base64-json-argv>")
		os.Exit(2)
	}

	detach := false
	logPath := ""
	if args[0] == "--detach" {
		if len(args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: rc-vm-exec --detach <logpath> <base64-json-argv>")
			os.Exit(2)
		}
		detach = true
		logPath = args[1]
		args = args[2:]
	}

	raw, err := base64.StdEncoding.DecodeString(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "decode base64 argv: %v\n", err)
		os.Exit(2)
	}
	var argv []string
	if err := json.Unmarshal(raw, &argv); err != nil || len(argv) == 0 {
		fmt.Fprintf(os.Stderr, "unmarshal argv: %v\n", err)
		os.Exit(2)
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	// Ensure C:\rc\bin is on PATH and home directories match rc Windows layout.
	env := os.Environ()
	cmd.Env = env

	if detach {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "mkdir log dir: %v\n", err)
			os.Exit(1)
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open log file: %v\n", err)
			os.Exit(1)
		}
		cmd.Stdout = f
		cmd.Stderr = f
		cmd.SysProcAttr = detachSysProcAttr()
		if err := cmd.Start(); err != nil {
			_ = f.Close()
			fmt.Fprintf(os.Stderr, "start detached process: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("PID=%d\n", cmd.Process.Pid)
		_ = f.Close()
		os.Exit(0)
	}

	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if st, ok := exitErr.Sys().(syscall.WaitStatus); ok {
				os.Exit(st.ExitStatus())
			}
			os.Exit(exitErr.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "exec failed: %v\n", err)
		os.Exit(127)
	}
}
