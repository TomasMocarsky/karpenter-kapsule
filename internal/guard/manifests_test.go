package guard

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/yaml"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
)

func scalars(node any, key string, visit func(key string, value any)) {
	switch n := node.(type) {
	case map[string]any:
		for k, v := range n {
			scalars(v, k, visit)
		}
	case []any:
		for _, v := range n {
			scalars(v, key, visit)
		}
	default:
		visit(key, n)
	}
}

func checkManifest(data []byte) []string {
	core := &coreoptions.Options{}
	set := &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("controller", flag.ContinueOnError)}
	set.SetOutput(io.Discard)
	for _, o := range []coreoptions.Injectable{core, &options.Options{}} {
		o.AddFlags(set)
	}
	ports := []float64{float64(core.MetricsPort), float64(core.HealthProbePort)}
	var problems []string
	visit := func(key string, value any) {
		switch v := value.(type) {
		case string:
			if strings.HasPrefix(v, "--") {
				if err := set.Parse([]string{v}); err != nil {
					problems = append(problems, fmt.Sprintf("argument %s: %v", v, err))
				}
			}
			if key == "scheme" && v != "http" {
				problems = append(problems, fmt.Sprintf("scheme %s: the controller serves plain HTTP", v))
			}
		case float64:
			if strings.HasSuffix(strings.ToLower(key), "port") && !slices.Contains(ports, v) {
				problems = append(problems, fmt.Sprintf("%s %v: the controller listens on %v", key, v, ports))
			}
		}
	}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for {
		raw, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return problems
		}
		var doc any
		if err == nil {
			err = yaml.Unmarshal(raw, &doc)
		}
		if err != nil {
			return append(problems, fmt.Sprintf("read the manifest: %v", err))
		}
		scalars(doc, "", visit)
	}
}

func TestManifestChecker(t *testing.T) {
	cases := []struct {
		name, data string
		want       int
	}{
		{"nothing to check", "kind: Namespace\n", 0},
		{"core flag", "args: [--health-probe-port=8081, --disable-leader-election]\n", 0},
		{"provider flag", "args: ['--cluster-name=$(CLUSTER_NAME)']\n", 0},
		{"unknown flag", "args: [--leader-elect]\n", 1},
		{"core flag with a bad value", "args: [--metrics-port=https]\n", 1},
		{"unknown flag in the second document", "kind: A\n---\nargs:\n- --metrics-cert-path=/certs\n", 1},
		{"unknown flag in a patch", "- op: add\n  path: /spec/template/spec/containers/0/args/0\n  value: --metrics-bind-address=:8443\n", 1},
		{"unknown flag in a comment", "# args: [--leader-elect]\nkind: A\n", 0},
		{"served ports", "ports: [{port: 8080, targetPort: 8080}, {containerPort: 8081}]\n", 0},
		{"other ports", "ports: [{port: 8443, targetPort: 8443}, {containerPort: 9090}]\n", 3},
		{"TLS metrics", "endpoints: [{port: https, scheme: https}]\n", 1},
		{"broken YAML", "a: [\n", 1},
	}
	for _, tc := range cases {
		if got := checkManifest([]byte(tc.data)); len(got) != tc.want {
			t.Errorf("%s: problems = %q, want %d", tc.name, got, tc.want)
		}
	}
}

func TestTheManifestsFitTheController(t *testing.T) {
	root := filepath.Join("..", "..", "config")
	files := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		for _, problem := range checkManifest(data) {
			t.Errorf("%s: %s", path, problem)
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("read %d manifests: %v", files, err)
	}
}
