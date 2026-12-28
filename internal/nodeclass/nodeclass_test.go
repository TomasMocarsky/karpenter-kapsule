package nodeclass_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/nodepool/readiness"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/cloudprovider"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/nodeclass"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi/fake"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

const (
	groupID      = "11111111-1111-4111-8111-111111111111"
	defaultID    = "22222222-2222-4222-8222-222222222222"
	missingID    = "33333333-3333-4333-8333-333333333333"
	unreachID    = "44444444-4444-4444-8444-444444444444"
	refusedID    = "55555555-5555-4555-8555-555555555555"
	projectID    = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"
	refusedCause = "insufficient permissions: read instance_security_group"
)

var (
	env   *testenv.Environment
	start = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
)

func TestMain(m *testing.M) {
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

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func group(id string, zone scw.Zone, projectDefault bool) *instance.SecurityGroup {
	return &instance.SecurityGroup{
		ID:                    id,
		Zone:                  zone,
		Name:                  "karpenter-nodes",
		Stateful:              true,
		InboundDefaultPolicy:  instance.SecurityGroupPolicyDrop,
		OutboundDefaultPolicy: instance.SecurityGroupPolicyAccept,
		Project:               projectID,
		ProjectDefault:        projectDefault,
	}
}

func newCloud(groups ...*instance.SecurityGroup) *fake.Cloud {
	cloud := fake.New(func() time.Time { return start })
	for _, sg := range groups {
		cloud.AddSecurityGroup(sg)
	}
	return cloud
}

func cleanupObject(t *testing.T, obj client.Object) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(env.Client.Delete(ctx, obj)); err != nil {
			t.Errorf("delete %s: %v", obj.GetName(), err)
		}
	})
}

func newClass(ctx context.Context, t *testing.T, name, securityGroup string) *v1alpha1.ScalewayNodeClass {
	t.Helper()
	nc := &v1alpha1.ScalewayNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ScalewayNodeClassSpec{
			Zone:             "fr-par-1",
			Image:            "ubuntu_noble",
			SecurityGroupID:  v1alpha1.UUID(securityGroup),
			PrivateNetworkID: "66666666-6666-4666-8666-666666666666",
			Tags:             []v1alpha1.Tag{"team=platform"},
		},
	}
	if err := env.Client.Create(ctx, nc); err != nil {
		t.Fatalf("create NodeClass %s: %v", name, err)
	}
	cleanupObject(t, nc)
	return nc
}

func newPool(ctx context.Context, t *testing.T, name, className string) *karpv1.NodePool {
	t.Helper()
	np := &karpv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
			NodeClassRef: &karpv1.NodeClassReference{Group: "autoscaling.pepecloud.io", Kind: "ScalewayNodeClass", Name: className},
			Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64"}}},
		}}},
	}
	if err := env.Client.Create(ctx, np); err != nil {
		t.Fatalf("create NodePool %s: %v", name, err)
	}
	cleanupObject(t, np)
	return np
}

func fresh(ctx context.Context, t *testing.T, nc *v1alpha1.ScalewayNodeClass) *v1alpha1.ScalewayNodeClass {
	t.Helper()
	latest := &v1alpha1.ScalewayNodeClass{}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
		t.Fatalf("read NodeClass %s: %v", nc.Name, err)
	}
	return latest
}

func condition(conditions []status.Condition, kind string) *status.Condition {
	for i := range conditions {
		if conditions[i].Type == kind {
			return &conditions[i]
		}
	}
	return nil
}

func readyOf(ctx context.Context, t *testing.T, nc *v1alpha1.ScalewayNodeClass) *status.Condition {
	t.Helper()
	return condition(fresh(ctx, t, nc).Status.Conditions, status.ConditionReady)
}

func reconcileClass(ctx context.Context, t *testing.T, api scwapi.API, nc *v1alpha1.ScalewayNodeClass) {
	t.Helper()
	res, err := nodeclass.NewController(env.Client, api, clocktesting.NewFakeClock(start), projectID).Reconcile(ctx, nc)
	if err != nil {
		t.Fatalf("Reconcile %s: %v", nc.Name, err)
	}
	if res.RequeueAfter != nodeclass.Interval {
		t.Fatalf("Reconcile %s asks to come back after %v, want %v: the checks run on their own schedule", nc.Name, res.RequeueAfter, nodeclass.Interval)
	}
}

func poolReadiness(ctx context.Context, t *testing.T, api scwapi.API, np *karpv1.NodePool) *status.Condition {
	t.Helper()
	pool := &karpv1.NodePool{}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(np), pool); err != nil {
		t.Fatalf("read NodePool %s: %v", np.Name, err)
	}
	core := readiness.NewController(clocktesting.NewFakeClock(start), env.Client, cloudprovider.New(env.Client, api, nil))
	if _, err := core.Reconcile(ctx, pool); err != nil {
		t.Fatalf("core readiness Reconcile %s: %v", np.Name, err)
	}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(np), pool); err != nil {
		t.Fatalf("read NodePool %s: %v", np.Name, err)
	}
	return condition(pool.Status.Conditions, karpv1.ConditionTypeNodeClassReady)
}

func requireNotReady(t *testing.T, cond *status.Condition, reason string, mentions ...string) {
	t.Helper()
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reason {
		t.Fatalf("Ready = %+v, want False with reason %s", cond, reason)
	}
	for _, m := range mentions {
		if !strings.Contains(cond.Message, m) {
			t.Fatalf("Ready message %q does not name %q", cond.Message, m)
		}
	}
}

func TestAValidClassIsReadyAndItsNodePoolToo(t *testing.T) {
	ctx := testContext(t)
	cloud := newCloud(group(groupID, scw.ZoneFrPar1, false))
	nc := newClass(ctx, t, "valid", groupID)
	reconcileClass(ctx, t, cloud, fresh(ctx, t, nc))
	if cond := readyOf(ctx, t, nc); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %+v, want True", cond)
	}
	calls := cloud.CalledWith("GetSecurityGroup")
	if len(calls) != 1 {
		t.Fatalf("GetSecurityGroup calls = %d, want 1: the check must ask the cloud", len(calls))
	}
	if req, ok := calls[0].(*instance.GetSecurityGroupRequest); !ok || req.Zone != scw.ZoneFrPar1 || req.SecurityGroupID != groupID {
		t.Fatalf("GetSecurityGroup request = %+v, want the class's zone and group", calls[0])
	}
	pool := newPool(ctx, t, "valid-pool", nc.Name)
	if cond := poolReadiness(ctx, t, cloud, pool); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("NodePool NodeClassReady = %+v, want True", cond)
	}
}

func TestASecurityGroupOutsideTheProjectIsNotReady(t *testing.T) {
	ctx := testContext(t)
	for name, project := range map[string]string{"other": "0d4f5c2e-8a7b-4c39-b1e2-9f8a7d6c5b40", "none": ""} {
		sg := group(groupID, scw.ZoneFrPar1, false)
		sg.Project = project
		nc := newClass(ctx, t, "project-"+name, groupID)
		reconcileClass(ctx, t, newCloud(sg), fresh(ctx, t, nc))
		requireNotReady(t, readyOf(ctx, t, nc), nodeclass.ReasonSecurityGroupIsForeign, groupID, projectID)
	}
}

func TestAMissingOrDefaultSecurityGroupIsNotReady(t *testing.T) {
	ctx := testContext(t)
	cases := []struct {
		name, group, reason string
		groups              []*instance.SecurityGroup
	}{
		{name: "missing", group: missingID, reason: nodeclass.ReasonSecurityGroupNotFound},
		{name: "other-zone", group: groupID, reason: nodeclass.ReasonSecurityGroupNotFound, groups: []*instance.SecurityGroup{group(groupID, scw.ZoneFrPar2, false)}},
		{name: "zone-default", group: defaultID, reason: nodeclass.ReasonSecurityGroupIsDefault, groups: []*instance.SecurityGroup{group(defaultID, scw.ZoneFrPar1, true)}},
	}
	for _, tc := range cases {
		cloud := newCloud(tc.groups...)
		nc := newClass(ctx, t, "sg-"+tc.name, tc.group)
		reconcileClass(ctx, t, cloud, fresh(ctx, t, nc))
		requireNotReady(t, readyOf(ctx, t, nc), tc.reason, tc.group, "fr-par-1")
		pool := newPool(ctx, t, "sg-"+tc.name+"-pool", nc.Name)
		if cond := poolReadiness(ctx, t, cloud, pool); cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != tc.reason {
			t.Fatalf("%s: NodePool NodeClassReady = %+v, want False with reason %s", tc.name, cond, tc.reason)
		}
	}
}

func TestAnUnreachableCloudIsCloudUnreachable(t *testing.T) {
	ctx := testContext(t)
	failures := map[string]error{
		"refused":  &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused at 10.0.0.1")},
		"deadline": context.DeadlineExceeded,
		"server":   &scw.ResponseError{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Message: "upstream overloaded"},
		"limited":  &scw.ResponseError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Message: "slow down"},
		"internal": &scw.ResponseError{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Message: "boom"},
	}
	for name, failure := range failures {
		cloud := newCloud(group(groupID, scw.ZoneFrPar1, false))
		cloud.NextError("GetSecurityGroup", failure)
		nc := newClass(ctx, t, "unreachable-"+name, groupID)
		reconcileClass(ctx, t, cloud, fresh(ctx, t, nc))
		cond := readyOf(ctx, t, nc)
		requireNotReady(t, cond, nodeclass.ReasonCloudUnreachable)
		if strings.Contains(cond.Message, failure.Error()) {
			t.Fatalf("%s: the Ready message carries the raw cloud error %q", name, cond.Message)
		}
	}
}

func TestAPermissionErrorIsUnauthorized(t *testing.T) {
	ctx := testContext(t)
	failures := map[string]error{
		"permissions":       &scw.PermissionsDeniedError{},
		"authentication":    &scw.DeniedAuthenticationError{Method: "api_key", Reason: "expired"},
		"authentication-v":  scw.DeniedAuthenticationError{Method: "api_key", Reason: "not_found"},
		"status-401":        &scw.ResponseError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Message: "bad key"},
		"status-403":        &scw.ResponseError{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Message: refusedCause},
		"wrapped-forbidden": fmt.Errorf("proxy: %w", &scw.ResponseError{StatusCode: http.StatusForbidden, Status: "403 Forbidden"}),
	}
	for name, failure := range failures {
		cloud := newCloud(group(groupID, scw.ZoneFrPar1, false))
		cloud.NextError("GetSecurityGroup", failure)
		nc := newClass(ctx, t, "refused-"+name, groupID)
		reconcileClass(ctx, t, cloud, fresh(ctx, t, nc))
		cond := readyOf(ctx, t, nc)
		requireNotReady(t, cond, nodeclass.ReasonUnauthorized, groupID)
		if strings.Contains(cond.Message, failure.Error()) || strings.Contains(cond.Message, refusedCause) {
			t.Fatalf("%s: the Ready message carries the raw cloud error %q", name, cond.Message)
		}
	}
}

func TestAnInvalidFieldIsNotReadyAndAsksNoCloud(t *testing.T) {
	ctx := testContext(t)
	bad := map[string]func(*v1alpha1.ScalewayNodeClassSpec){
		"spec.zone":              func(s *v1alpha1.ScalewayNodeClassSpec) { s.Zone = "fr-par-1\nruncmd: [evil]" },
		"spec.image":             func(s *v1alpha1.ScalewayNodeClassSpec) { s.Image = strings.Repeat("evil", 2500) },
		"spec.tags[0]":           func(s *v1alpha1.ScalewayNodeClassSpec) { s.Tags = []v1alpha1.Tag{"team=pla\x00tform-evil"} },
		"spec.securityGroupID":   func(s *v1alpha1.ScalewayNodeClassSpec) { s.SecurityGroupID = "EVIL1111-1111-4111-8111-111111111111" },
		"spec.rootVolume.sizeGB": func(s *v1alpha1.ScalewayNodeClassSpec) { s.RootVolume.SizeGB = 5 },
		"spec.bootstrap.type":    func(s *v1alpha1.ScalewayNodeClassSpec) { s.Bootstrap.Type = "evil-script" },
	}
	i := 0
	for field, apply := range bad {
		i++
		cloud := newCloud(group(groupID, scw.ZoneFrPar1, false))
		nc := newClass(ctx, t, fmt.Sprintf("invalid-%d", i), groupID)
		admitted := fresh(ctx, t, nc)
		apply(&admitted.Spec)
		reconcileClass(ctx, t, cloud, admitted)
		cond := readyOf(ctx, t, nc)
		requireNotReady(t, cond, nodeclass.ReasonInvalidField, field)
		if strings.Contains(cond.Message, "evil") {
			t.Fatalf("%s: the Ready message echoes the invalid value: %q", field, cond.Message)
		}
		if calls := cloud.Calls(); len(calls) != 0 {
			t.Fatalf("%s: an invalid class made %d cloud calls", field, len(calls))
		}
	}
}

func TestTheConditionCarriesTheObservedGeneration(t *testing.T) {
	ctx := testContext(t)
	cloud := newCloud(group(groupID, scw.ZoneFrPar1, false))
	nc := newClass(ctx, t, "generations", groupID)
	reconcileClass(ctx, t, cloud, fresh(ctx, t, nc))
	first := fresh(ctx, t, nc)
	if cond := condition(first.Status.Conditions, status.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != first.Generation {
		t.Fatalf("Ready = %+v at generation %d, want True observed at that generation", cond, first.Generation)
	}
	before := first.Generation
	first.Spec.Tags = append(first.Spec.Tags, "env=prod")
	if err := env.Client.Update(ctx, first); err != nil {
		t.Fatalf("update NodeClass: %v", err)
	}
	second := fresh(ctx, t, nc)
	if second.Generation <= before {
		t.Fatalf("generation %d did not move past %d", second.Generation, before)
	}
	reconcileClass(ctx, t, cloud, second)
	latest := fresh(ctx, t, nc)
	if cond := condition(latest.Status.Conditions, status.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != latest.Generation {
		t.Fatalf("Ready = %+v at generation %d, want True observed at the new generation", cond, latest.Generation)
	}
}

type scriptedAPI struct {
	scwapi.API
	failures map[string]error
}

func (s *scriptedAPI) GetSecurityGroup(ctx context.Context, req *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error) {
	if err, ok := s.failures[req.SecurityGroupID]; ok {
		return nil, err
	}
	return s.API.GetSecurityGroup(ctx, req)
}

func freePort(ctx context.Context, t *testing.T) int {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("address %T", l.Addr())
	}
	if err = l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return addr.Port
}

func probe(ctx context.Context, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		return 0, closeErr
	}
	return resp.StatusCode, nil
}

func TestReadyzStaysUpWhateverTheCloudSays(t *testing.T) {
	ctx := testContext(t)
	port := freePort(ctx, t)
	mgr, err := manager.New(env.Config, manager.Options{
		Scheme:                 scheme.Scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: fmt.Sprintf("127.0.0.1:%d", port),
		Controller:             ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	if err = mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		t.Fatalf("readyz: %v", err)
	}
	if err = mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		t.Fatalf("healthz: %v", err)
	}
	api := &scriptedAPI{API: newCloud(group(groupID, scw.ZoneFrPar1, false)), failures: map[string]error{
		unreachID: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
		refusedID: &scw.PermissionsDeniedError{},
	}}
	if err = nodeclass.NewController(mgr.GetClient(), api, clocktesting.NewFakeClock(start), projectID).Register(ctx, mgr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(runCtx) }()
	stop := func() {
		cancel()
		if startErr := <-done; startErr != nil {
			t.Errorf("manager: %v", startErr)
		}
	}
	defer stop()
	want := map[string]string{
		"probe-valid":       "",
		"probe-missing":     nodeclass.ReasonSecurityGroupNotFound,
		"probe-unreachable": nodeclass.ReasonCloudUnreachable,
		"probe-refused":     nodeclass.ReasonUnauthorized,
	}
	groups := map[string]string{"probe-valid": groupID, "probe-missing": missingID, "probe-unreachable": unreachID, "probe-refused": refusedID}
	classes := map[string]*v1alpha1.ScalewayNodeClass{}
	for name, id := range groups {
		classes[name] = newClass(ctx, t, name, id)
	}
	deadline := time.Now().Add(20 * time.Second)
	for name, reason := range want {
		for {
			cond := condition(fresh(ctx, t, classes[name]).Status.Conditions, status.ConditionReady)
			if cond != nil && ((reason == "" && cond.Status == metav1.ConditionTrue) || (reason != "" && cond.Status == metav1.ConditionFalse && cond.Reason == reason)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: Ready = %+v after 20 s, want reason %q from the registered controller", name, cond, reason)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for _, path := range []string{"/readyz", "/healthz"} {
		code, probeErr := probe(ctx, fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
		if probeErr != nil || code != http.StatusOK {
			t.Fatalf("GET %s = %d, %v; want 200 while NodeClasses are not Ready", path, code, probeErr)
		}
	}
}

func TestADeletedClassIsNoError(t *testing.T) {
	ctx := testContext(t)
	cloud := newCloud(group(groupID, scw.ZoneFrPar1, false))
	nc := newClass(ctx, t, "gone", groupID)
	stale := fresh(ctx, t, nc)
	if err := env.Client.Delete(ctx, nc); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := nodeclass.NewController(env.Client, cloud, clocktesting.NewFakeClock(start), projectID).Reconcile(ctx, stale); err != nil {
		t.Fatalf("Reconcile of a deleted class = %v, want nil", err)
	}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(nc), &v1alpha1.ScalewayNodeClass{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the deleted class came back: %v", err)
	}
}
