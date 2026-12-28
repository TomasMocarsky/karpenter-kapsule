package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

const (
	home       = "karpenter"
	upTimeout  = 90 * time.Second
	homeNodeID = systemPool
)

func installChart(ctx context.Context, t *testing.T, set ...string) []string {
	t.Helper()
	root, err := testenv.ModuleRoot()
	if err != nil {
		t.Fatalf("module root: %v", err)
	}
	bin := os.Getenv("HELM")
	if bin == "" {
		bin = filepath.Join(root, "bin", "helm")
	}
	cmd := exec.CommandContext(ctx, bin, "template", "karpenter", filepath.Join(root, "chart"), "--namespace", home, "--kube-version", "1.36.0",
		"--set", "image.repository=registry.example.org/k", "--set", "image.tag=test", "--set", "credentialsSecret=key",
		"--set", "settings.clusterName=sandbox", "--set", "settings.clusterID="+kapsuleID, "--set", "settings.region=pl-waw", "--set", "settings.projectID="+projectID)
	for _, value := range set {
		cmd.Args = append(cmd.Args, "--set", value)
	}
	dir := t.TempDir()
	cmd.Env = []string{"HOME=" + dir}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("render the chart: %v", err)
	}
	if err := client.IgnoreAlreadyExists(env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: home}})); err != nil {
		t.Fatalf("create the namespace: %v", err)
	}
	var args []string
	for reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(out))); ; {
		raw, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return args
		}
		u := &unstructured.Unstructured{}
		if err != nil || yaml.Unmarshal(raw, &u.Object) != nil {
			t.Fatalf("read the chart: %v", err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if u.GetKind() == "Deployment" {
			d := &appsv1.Deployment{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, d); err != nil {
				t.Fatalf("read the Deployment: %v", err)
			}
			args = d.Spec.Template.Spec.Containers[0].Args
		}
		if err := client.IgnoreAlreadyExists(env.Client.Create(ctx, u)); err != nil {
			t.Fatalf("install %s %s: %v", u.GetKind(), u.GetName(), err)
		}
	}
}

func create(ctx context.Context, t *testing.T, objects ...client.Object) {
	t.Helper()
	for _, o := range objects {
		if err := env.Client.Create(ctx, o); err != nil {
			t.Fatalf("create %T %s: %v", o, o.GetName(), err)
		}
	}
}

func pod(namespace, name, node, cpu string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{
			Name: "main", Image: "registry.example.org/pause", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}},
		}}},
	}
}

func nodePool() *karpv1.NodePool {
	return &karpv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: karpv1.NodePoolSpec{
			Limits:     karpv1.Limits{corev1.ResourceCPU: resource.MustParse("3")},
			Disruption: karpv1.Disruption{ConsolidationPolicy: karpv1.ConsolidationPolicyWhenEmpty, ConsolidateAfter: karpv1.MustParseNillableDuration("1s")},
			Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
				NodeClassRef: &karpv1.NodeClassReference{Group: v1alpha1.SchemeGroupVersion.Group, Kind: "KapsuleNodeClass", Name: "default"},
				Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"DEV1-M"}}},
			}},
		},
	}
}

func TestAPodGetsAServerAndTheServerGoesWithThePod(t *testing.T) {
	t.Run("without a break", func(t *testing.T) { cycle(t, false) })
	t.Run("with a restart while the server starts", func(t *testing.T) { cycle(t, true) })
}

func cycle(t *testing.T, restart bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	args := installChart(ctx, t)
	cloud := newScaleway(t)
	system := kubeNode(cloud.pools[0], cloud.nodes[homeNodeID], "1")
	if err := join(ctx, system); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	class := &v1alpha1.KapsuleNodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: v1alpha1.KapsuleNodeClassSpec{PublicIP: true, Zones: []v1alpha1.KapsuleZone{{Name: string(kapsuleZone), SecurityGroupID: kapsuleGroup}}}}
	self, pools := pod(home, host, system.Name, "250m"), nodePool()
	create(ctx, t, self, class, pools)
	t.Cleanup(func() {
		clean, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		for _, o := range []client.Object{self, class, pools, system} {
			if err := client.IgnoreNotFound(env.Client.Delete(clean, o, client.GracePeriodSeconds(0))); err != nil {
				t.Errorf("remove %T: %v", o, err)
			}
		}
	})
	simulation, end := context.WithCancel(ctx)
	defer end()
	go cloud.run(simulation)

	c := startOnKapsule(ctx, t, cloud, args)
	defer func() { c.stop(t) }()
	app := pod(metav1.NamespaceDefault, "app", "", "2")
	create(ctx, t, app)
	if restart {
		wait(ctx, t, &c, cloud, "a request for a pool", func() bool { return len(cloud.created) == 1 })
		c.stop(t)
		c = startOnKapsule(ctx, t, cloud, args)
	}
	nodes := &corev1.NodeList{}
	claims := &karpv1.NodeClaimList{}
	wait(ctx, t, &c, cloud, "the pod on an initialized node", func() bool {
		return env.Client.Get(ctx, client.ObjectKeyFromObject(app), app) == nil && app.Spec.NodeName != "" &&
			env.Client.List(ctx, claims) == nil && len(claims.Items) == 1 && claims.Items[0].StatusConditions().Get(karpv1.ConditionTypeInitialized).IsTrue()
	})
	cloud.mu.Lock()
	if len(cloud.created) != 1 {
		t.Fatalf("%d pools were requested, want 1", len(cloud.created))
	}
	req := cloud.created[0]
	cloud.mu.Unlock()
	name := "karpenter-" + string(claims.Items[0].UID)
	if req.Name != name || req.Size != 1 || req.Autoscaling || req.PublicIPDisabled || req.NodeType != "DEV1-M" || req.SecurityGroupID == nil || *req.SecurityGroupID != kapsuleGroup {
		t.Errorf("the request for the pool is %+v", req)
	}
	if app.Spec.NodeName == system.Name || claims.Items[0].Status.NodeName != app.Spec.NodeName {
		t.Errorf("the pod runs on %s, the new node is %s", app.Spec.NodeName, claims.Items[0].Status.NodeName)
	}

	if err := env.Client.Delete(ctx, app, client.GracePeriodSeconds(0)); err != nil {
		t.Fatalf("delete the pod: %v", err)
	}
	wait(ctx, t, &c, cloud, "only the system pool and its node", func() bool {
		return len(cloud.pools) == 1 && env.Client.List(ctx, nodes) == nil && len(nodes.Items) == 1 && env.Client.List(ctx, claims) == nil && len(claims.Items) == 0
	})
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.created) != 1 || slices.Contains(cloud.deleted, systemPool) || cloud.pools[0].ID != systemPool || nodes.Items[0].Name != system.Name {
		t.Errorf("created %d pools, deleted %q, left %s with node %s", len(cloud.created), cloud.deleted, cloud.pools[0].ID, nodes.Items[0].Name)
	}
	if len(cloud.unknown)+len(cloud.problems) > 0 {
		t.Errorf("unexpected calls %q, problems %v", cloud.unknown, cloud.problems)
	}
}

func startOnKapsule(ctx context.Context, t *testing.T, cloud *scaleway, args []string) *controller {
	t.Helper()
	user := envtest.User{Name: "system:serviceaccount:" + home + ":karpenter", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + home}}
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "--credentials-dir=") })
	return startWith(ctx, t, user, args, simulated+"="+cloud.URL, "SYSTEM_NAMESPACE="+home)
}

func (c *controller) stop(t *testing.T) {
	t.Helper()
	if c.stopped {
		return
	}
	c.stopped = true
	if err := c.cmd.Process.Kill(); err != nil {
		t.Errorf("stop the controller: %v", err)
	}
	if err := c.cmd.Wait(); err == nil {
		t.Error("the controller ended on its own")
	}
	for line := range strings.Lines(c.output.String()) {
		if strings.Contains(line, "forbidden") || strings.Contains(line, "panic") || strings.Contains(line, "DATA RACE") || strings.Contains(line, "no instance type catalog") {
			t.Errorf("the controller says: %s", line)
		}
	}
}

func wait(ctx context.Context, t *testing.T, c **controller, cloud *scaleway, what string, done func() bool) {
	t.Helper()
	for limit := time.Now().Add(upTimeout); time.Now().Before(limit) && ctx.Err() == nil; time.Sleep(tick) {
		cloud.mu.Lock()
		ok := done()
		cloud.mu.Unlock()
		if ok {
			return
		}
	}
	(*c).stop(t)
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	t.Fatalf("never reached: %s; unexpected calls %q, problems %v\n%s", what, cloud.unknown, cloud.problems, (*c).output.String())
}
