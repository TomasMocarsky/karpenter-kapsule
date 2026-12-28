package userdata

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const stub = `#!/bin/sh
echo "${0##*/} $1" >> "$RAN"
[ "$(wc -l < "$RAN")" -ne "$FAIL_AT" ]
`

func shellify(cmds [][]string) string {
	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	for _, cmd := range cmds {
		quoted := make([]string, len(cmd))
		for i, arg := range cmd {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
		script.WriteString(strings.Join(quoted, " ") + "\n")
	}
	return script.String()
}

func boot(t *testing.T, cmds [][]string, failAt int) ([]string, error) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"runcmd": shellify(cmds)}
	for _, name := range []string{"apt-get", "apt-mark", "curl", "kubeadm", "modprobe", "sysctl", "systemctl"} {
		files[name] = stub
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	ran := filepath.Join(dir, "ran")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(dir, "runcmd"))
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "RAN=" + ran, "FAIL_AT=" + strconv.Itoa(failAt)}
	out, runErr := cmd.CombinedOutput()
	raw, err := os.ReadFile(ran)
	if err != nil {
		t.Fatalf("no command ran: %v, output %s", err, out)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n"), runErr
}

func TestAFailedStepStopsTheLaterOnes(t *testing.T) {
	cmds := rendered(t, params(t)).config.RunCmd
	all, err := boot(t, cmds, 0)
	if err != nil || len(all) != 9 || all[8] != "kubeadm join" {
		t.Fatalf("a boot without a fault ran %q, %v; want nine steps up to kubeadm join", all, err)
	}
	for i, step := range all {
		ran, err := boot(t, cmds, i+1)
		if err == nil || !slices.Equal(ran, all[:i+1]) {
			t.Errorf("after a failed %q the node also ran %q, exit %v; want a failed script and no later step", step, ran[min(i+1, len(ran)):], err)
		}
	}
}

func TestDownloadsTryAgainAndTheInstallWaitsForTheDpkgLock(t *testing.T) {
	want := map[string][]string{
		"curl":    {"--retry", "--retry-connrefused", "--max-time"},
		"update":  {"Acquire::Retries=5"},
		"install": {"Acquire::Retries=5", "DPkg::Lock::Timeout=300"},
	}
	for _, cmd := range rendered(t, params(t)).config.RunCmd {
		for step, options := range want {
			if !slices.Contains(cmd, step) {
				continue
			}
			for _, option := range options {
				if !slices.Contains(cmd, option) {
					t.Errorf("%s runs without %s: %q", step, option, cmd)
				}
			}
			delete(want, step)
		}
	}
	if len(want) != 0 {
		t.Errorf("no step for %v", want)
	}
}
