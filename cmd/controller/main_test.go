package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/nodeclass"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

const (
	runMain   = "KARPENTER_TEST_RUN_MAIN"
	simulated = "KARPENTER_TEST_SCALEWAY"
)

var env *testenv.Environment

func TestMain(m *testing.M) {
	if os.Getenv(runMain) != "" {
		if target, err := url.Parse(os.Getenv(simulated)); err == nil && target.Host != "" {
			http.DefaultTransport = &redirect{next: http.DefaultTransport, target: target}
		}
		main()
		return
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	e, err := testenv.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env = e
	defer func() {
		if stopErr := env.Stop(); stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()
	return m.Run()
}

type controller struct {
	cmd     *exec.Cmd
	output  bytes.Buffer
	ready   string
	stopped bool
}

func start(ctx context.Context, t *testing.T, user envtest.User, clusterName string) *controller {
	t.Helper()
	return startWith(ctx, t, user, []string{"--cluster-name=" + clusterName, "--project-id=" + projectID, "--backend=self-managed"}, "HTTPS_PROXY=http://127.0.0.1:1")
}

func startWith(ctx context.Context, t *testing.T, user envtest.User, args []string, vars ...string) *controller {
	t.Helper()
	account, err := env.AddUser(user, nil)
	if err != nil {
		t.Fatalf("add user %s: %v", user.Name, err)
	}
	kubeconfig, err := account.KubeConfig()
	if err != nil {
		t.Fatalf("kubeconfig of %s: %v", user.Name, err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "kubeconfig")
	if err = os.WriteFile(path, kubeconfig, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	probe, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	address, ok := probe.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("probe address = %v", probe.Addr())
	}
	if err = probe.Close(); err != nil {
		t.Fatalf("free the port: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("find the test binary: %v", err)
	}
	c := &controller{ready: "http://" + address.String() + "/readyz"}
	c.cmd = exec.CommandContext(ctx, exe, append(args,
		"--credentials-dir="+keyFolder(t),
		"--disable-leader-election=true",
		"--metrics-port=0",
		"--health-probe-port="+strconv.Itoa(address.Port),
	)...)
	c.cmd.Env = append([]string{runMain + "=1", "KUBECONFIG=" + path, "HOME=" + dir}, vars...)
	c.cmd.Stdout, c.cmd.Stderr = &c.output, &c.output
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start the controller: %v", err)
	}
	return c
}

func keyFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range map[string]string{"SCW_ACCESS_KEY": "SCW0123456789ABCDEFG", "SCW_SECRET_KEY": "5e7a11ed-0000-4000-8000-00000000beef"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func (c *controller) serves(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ready, http.NoBody)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	return resp.Body.Close() == nil && resp.StatusCode == http.StatusOK
}

func TestTheControllerDoesNotStartWithoutAClusterIdentity(t *testing.T) {
	admin := envtest.User{Name: "identity-admin", Groups: []string{"system:masters"}}
	cases := []struct {
		name, cluster, output string
		user                  envtest.User
	}{
		{name: "kube-system unreadable", cluster: "prod", user: envtest.User{Name: "identity-nobody"}, output: "kube-system"},
		{name: "cluster name is no label value", cluster: "a=b", user: admin, output: "CLUSTER_NAME"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			c := start(ctx, t, tc.user, tc.cluster)
			err := c.cmd.Wait()
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() <= 0 {
				t.Fatalf("the controller ended with %v (%v), want a non-zero exit of its own:\n%s", err, ctx.Err(), c.output.String())
			}
			if !strings.Contains(c.output.String(), tc.output) {
				t.Fatalf("the output does not name %s:\n%s", tc.output, c.output.String())
			}
		})
	}
}

func TestReadyzStaysUpWithTheCloudUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	nc := &v1alpha1.ScalewayNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "main-unreachable"},
		Spec: v1alpha1.ScalewayNodeClassSpec{
			Zone:             "fr-par-1",
			Image:            "ubuntu_noble",
			SecurityGroupID:  "11111111-1111-4111-8111-111111111111",
			PrivateNetworkID: "22222222-2222-4222-8222-222222222222",
		},
	}
	if err := env.Client.Create(ctx, nc); err != nil {
		t.Fatalf("create the NodeClass: %v", err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		if err := env.Client.Delete(cleanup, nc); err != nil {
			t.Errorf("delete the NodeClass: %v", err)
		}
	})
	c := start(ctx, t, envtest.User{Name: "readyz-admin", Groups: []string{"system:masters"}}, "prod")
	stop := func() string {
		if err := c.cmd.Process.Kill(); err != nil {
			t.Errorf("stop the controller: %v", err)
		}
		if err := c.cmd.Wait(); err == nil {
			t.Error("the controller ended on its own")
		}
		return c.output.String()
	}
	reason := ""
	for ctx.Err() == nil && reason != nodeclass.ReasonCloudUnreachable {
		time.Sleep(100 * time.Millisecond)
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(nc), nc); err != nil {
			t.Fatalf("read the NodeClass: %v\n%s", err, stop())
		}
		if ready := nc.StatusConditions().Get(status.ConditionReady); ready != nil {
			reason = ready.Reason
		}
	}
	if up := c.serves(ctx); !up || reason != nodeclass.ReasonCloudUnreachable {
		t.Fatalf("readyz up = %v with NodeClass reason %q; want it up with %s\n%s", up, reason, nodeclass.ReasonCloudUnreachable, stop())
	}
	stop()
}
