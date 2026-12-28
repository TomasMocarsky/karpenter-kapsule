package options_test

import (
	"context"
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
)

func unsetenv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("unset %s: %v", name, err)
	}
}

const project = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"

func cleanEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"CLUSTER_NAME", "SCW_DEBUG", "SCALEWAY_FEATURE_GATES"} {
		unsetenv(t, name)
	}
	t.Setenv("SCALEWAY_PROJECT_ID", project)
}

func flagSet() *coreoptions.FlagSet {
	fs := &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("test", flag.ContinueOnError)}
	fs.SetOutput(io.Discard)
	return fs
}

func parse(args ...string) (*options.Options, error) {
	return parseRaw(append([]string{"--backend=self-managed", "--credentials-dir=/etc/scaleway"}, args...)...)
}

func parseRaw(args ...string) (*options.Options, error) {
	fs := flagSet()
	o := &options.Options{}
	o.AddFlags(fs)
	err := o.Parse(fs, args...)
	return o, err
}

func TestClusterNameIsRequired(t *testing.T) {
	cleanEnv(t)
	for _, args := range [][]string{nil, {"--cluster-name="}, {"--cluster-name", "  "}} {
		if _, err := parse(args...); !errors.Is(err, options.ErrNoClusterName) {
			t.Fatalf("Parse(%q) = %v, want ErrNoClusterName", args, err)
		}
	}
	if err := (&options.Options{}).Validate(); !errors.Is(err, options.ErrNoClusterName) {
		t.Fatalf("Validate of empty options = %v, want ErrNoClusterName", err)
	}
	if o, err := parse("--cluster-name=prod"); err != nil || o.ClusterName != "prod" {
		t.Fatalf("Parse(--cluster-name=prod) = %+v, %v", o, err)
	}
	t.Setenv("CLUSTER_NAME", "from-env")
	if o, err := parse(); err != nil || o.ClusterName != "from-env" {
		t.Fatalf("CLUSTER_NAME=from-env gave %+v, %v", o, err)
	}
	if o, err := parse("--cluster-name=from-flag"); err != nil || o.ClusterName != "from-flag" {
		t.Fatalf("the flag did not override CLUSTER_NAME: %+v, %v", o, err)
	}
}

func TestClusterNameMustBeALabelValue(t *testing.T) {
	cleanEnv(t)
	for _, name := range []string{" prod ", "prod cluster", "a=b", "a:b", "team/prod", "-prod", "prod-", "pr\nod", "\u00e9", strings.Repeat("a", 64)} {
		if _, err := parse("--cluster-name=" + name); !errors.Is(err, options.ErrClusterName) {
			t.Errorf("Parse(--cluster-name=%q) = %v, want ErrClusterName", name, err)
		}
		if _, err := ownership.ReadIdentity(context.Background(), nil, name); !errors.Is(err, ownership.ErrClusterName) {
			t.Errorf("ReadIdentity(%q) = %v, want the same refusal", name, err)
		}
	}
	for _, name := range []string{"prod", "Prod_1.eu-west", strings.Repeat("a", 63)} {
		if o, err := parse("--cluster-name=" + name); err != nil || o.ClusterName != name {
			t.Errorf("Parse(--cluster-name=%s) = %+v, %v", name, o, err)
		}
	}
}

func TestProjectIDIsARequiredLowerCaseUUID(t *testing.T) {
	cleanEnv(t)
	unsetenv(t, "SCALEWAY_PROJECT_ID")
	t.Setenv("SCW_DEFAULT_PROJECT_ID", project)
	for _, id := range []string{"", " ", "default", strings.ToUpper(project), " " + project, project + "\n", "{" + project + "}", strings.ReplaceAll(project, "-", "")} {
		if _, err := parse("--cluster-name=prod", "--project-id="+id); !errors.Is(err, options.ErrProjectID) {
			t.Errorf("Parse(--project-id=%q) = %v, want ErrProjectID", id, err)
		}
	}
	if _, err := parse("--cluster-name=prod"); !errors.Is(err, options.ErrProjectID) {
		t.Errorf("Parse without a Project = %v, want ErrProjectID", err)
	}
	if o, err := parse("--cluster-name=prod", "--project-id="+project); err != nil || o.ProjectID != project {
		t.Errorf("Parse(--project-id=%s) = %+v, %v", project, o, err)
	}
	t.Setenv("SCALEWAY_PROJECT_ID", "0d4f5c2e-8a7b-4c39-b1e2-9f8a7d6c5b40")
	if o, err := parse("--cluster-name=prod"); err != nil || o.ProjectID != "0d4f5c2e-8a7b-4c39-b1e2-9f8a7d6c5b40" {
		t.Errorf("SCALEWAY_PROJECT_ID gave %+v, %v", o, err)
	}
	if o, err := parse("--cluster-name=prod", "--project-id="+project); err != nil || o.ProjectID != project {
		t.Errorf("the flag did not override SCALEWAY_PROJECT_ID: %+v, %v", o, err)
	}
}

func TestSCWDebugIsRefused(t *testing.T) {
	cleanEnv(t)
	for _, value := range []string{"true", "1", "false", ""} {
		t.Setenv("SCW_DEBUG", value)
		if _, err := parse("--cluster-name=prod"); !errors.Is(err, options.ErrDebugEnv) {
			t.Fatalf("SCW_DEBUG=%q gave %v, want ErrDebugEnv", value, err)
		}
	}
	unsetenv(t, "SCW_DEBUG")
	if _, err := parse("--cluster-name=prod"); err != nil {
		t.Fatalf("without SCW_DEBUG: %v", err)
	}
}

func TestFeatureGates(t *testing.T) {
	cases := []struct {
		name string
		env  string
		args []string
		want options.FeatureGates
		err  error
	}{
		{name: "off by default"},
		{name: "flag on", args: []string{"--scaleway-feature-gates=IPv6=true"}, want: options.FeatureGates{IPv6: true}},
		{name: "flag off", args: []string{"--scaleway-feature-gates=IPv6=false"}},
		{name: "env on", env: "IPv6=true", want: options.FeatureGates{IPv6: true}},
		{name: "flag beats env", env: "IPv6=true", args: []string{"--scaleway-feature-gates=IPv6=false"}},
		{name: "unknown", args: []string{"--scaleway-feature-gates=Foo=true"}, err: options.ErrUnknownGate},
		{name: "unknown after known", args: []string{"--scaleway-feature-gates=IPv6=true,Foo=false"}, err: options.ErrUnknownGate},
		{name: "wrong case", args: []string{"--scaleway-feature-gates=ipv6=true"}, err: options.ErrUnknownGate},
		{name: "unknown in env", env: "NodeRepair=true", err: options.ErrUnknownGate},
		{name: "no value", args: []string{"--scaleway-feature-gates=IPv6"}, err: options.ErrBadGateValue},
		{name: "not a bool", args: []string{"--scaleway-feature-gates=IPv6=maybe"}, err: options.ErrBadGateValue},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleanEnv(t)
			if tc.env != "" {
				t.Setenv("SCALEWAY_FEATURE_GATES", tc.env)
			}
			o, err := parse(append([]string{"--cluster-name=prod"}, tc.args...)...)
			if !errors.Is(err, tc.err) {
				t.Fatalf("Parse = %v, want %v", err, tc.err)
			}
			if err == nil && o.FeatureGates != tc.want {
				t.Fatalf("gates = %+v, want %+v", o.FeatureGates, tc.want)
			}
		})
	}
}

func envNamesRead(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	var names []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if value, err := strconv.Unquote(lit.Value); err == nil && envName.MatchString(value) {
					names = append(names, value)
				}
			}
			return true
		})
	}
	slices.Sort(names)
	return names
}

var envName = regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]*)*$`)

func TestNoFlagSetsTheClusterUID(t *testing.T) {
	cleanEnv(t)
	core := flagSet()
	(&coreoptions.Options{}).AddFlags(core)
	coreFlags := 0
	core.VisitAll(func(f *flag.Flag) {
		coreFlags++
		for _, banned := range []string{"uid", "cluster-id", "identity", "kube-system"} {
			if strings.Contains(strings.ToLower(f.Name), banned) {
				t.Errorf("core flag --%s could carry the cluster UID", f.Name)
			}
		}
	})
	if coreFlags < 20 {
		t.Fatalf("visited %d core flags, the flag walk is broken", coreFlags)
	}

	provider := flagSet()
	(&options.Options{}).AddFlags(provider)
	var flags []string
	provider.VisitAll(func(f *flag.Flag) { flags = append(flags, f.Name) })
	if want := []string{"backend", "cluster-id", "cluster-name", "credentials-dir", "project-id", "region", "scaleway-feature-gates"}; !slices.Equal(flags, want) {
		t.Errorf("provider flags = %v, want exactly %v: a new flag needs a reviewed change to this rule", flags, want)
	}

	var shape []string
	fields := reflect.TypeFor[options.Options]()
	for i := range fields.NumField() {
		shape = append(shape, fields.Field(i).Name+" "+fields.Field(i).Type.String())
	}
	if want := []string{"ClusterName string", "ProjectID string", "Backend string", "ClusterID string", "Region string", "CredentialsDir string", "FeatureGates options.FeatureGates", "gates string"}; !slices.Equal(shape, want) {
		t.Errorf("options fields = %q, want exactly %q: no field may hold a cluster UID", shape, want)
	}
	gates := reflect.TypeFor[options.FeatureGates]()
	for i := range gates.NumField() {
		if gates.Field(i).Type.Kind() != reflect.Bool {
			t.Errorf("feature gate %s is a %s, want bool", gates.Field(i).Name, gates.Field(i).Type)
		}
	}

	if got, want := envNamesRead(t), []string{"CLUSTER_NAME", "SCALEWAY_FEATURE_GATES", "SCALEWAY_PROJECT_ID", "SCW_DEBUG"}; !slices.Equal(got, want) {
		t.Errorf("options read env names %v, want exactly %v", got, want)
	}

	for _, args := range [][]string{nil, {"--cluster-name=prod"}} {
		before, beforeErr := parse(args...)
		for _, name := range []string{"CLUSTER_UID", "KARPENTER_CLUSTER_UID", "SCALEWAY_CLUSTER_UID", "SCW_CLUSTER_UID", "CLUSTER_ID", "KUBE_SYSTEM_UID", "KUBE_SYSTEM_ID", "UID"} {
			t.Setenv(name, "11111111-1111-1111-1111-111111111111")
		}
		after, afterErr := parse(args...)
		if !reflect.DeepEqual(before, after) || !errors.Is(afterErr, beforeErr) {
			t.Errorf("args %v: UID-like env vars changed the options from %+v, %v to %+v, %v", args, before, beforeErr, after, afterErr)
		}
		for _, name := range []string{"CLUSTER_UID", "KARPENTER_CLUSTER_UID", "SCALEWAY_CLUSTER_UID", "SCW_CLUSTER_UID", "CLUSTER_ID", "KUBE_SYSTEM_UID", "KUBE_SYSTEM_ID", "UID"} {
			unsetenv(t, name)
		}
	}
}

func TestRegisteredWithCoreOnce(t *testing.T) {
	registered := 0
	for _, injectable := range coreoptions.Injectables {
		if _, ok := injectable.(*options.Options); ok {
			registered++
		}
	}
	if registered != 1 {
		t.Fatalf("provider options registered %d times with core, want once", registered)
	}
}

func TestContextRoundTrip(t *testing.T) {
	o := &options.Options{ClusterName: "prod"}
	if got := options.FromContext(o.ToContext(context.Background())); got != o {
		t.Fatalf("FromContext = %+v, want the stored options", got)
	}
	if got := options.FromContext(context.Background()); got != nil {
		t.Fatalf("FromContext of a bare context = %+v, want nil", got)
	}
}
