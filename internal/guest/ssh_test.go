package guest

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestEncodeArgv(t *testing.T) {
	want := []string{"rc-kube.exe", "serve", "--socket", `\\.\pipe\rc-kube`}
	encoded, err := EncodeArgv(want)
	if err != nil {
		t.Fatalf("EncodeArgv failed: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	var got []string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("length mismatch: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("argv[%d]=%q want %q", i, got[i], want[i])
		}
	}
}

func TestBuildInteractiveTaskScript(t *testing.T) {
	script := BuildInteractiveTaskScript("agent", "rc-kube-serve", "WyJyYy1rdWJlLmV4ZSJd", `C:\rc\logs\rc-kube.log`)

	required := []string{
		"$sshUser = 'agent'",
		"$taskName = 'rc-kube-serve'",
		"New-ScheduledTaskTrigger -AtLogOn -User $sshUser",
		"New-ScheduledTaskPrincipal -UserId $sshUser -LogonType Interactive -RunLevel Highest",
		"-ExecutionTimeLimit ([TimeSpan]::Zero)",
		"-MultipleInstances IgnoreNew",
		"-RestartCount 3",
		"-RestartInterval (New-TimeSpan -Minutes 1)",
		"Register-ScheduledTask -TaskName $taskName -Action $act -Trigger $trg -Principal $pri -Settings $set -Force",
		"Start-ScheduledTask -TaskName $taskName",
		"exit $LASTEXITCODE",
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("interactive task script missing expected snippet %q", want)
		}
	}
}
