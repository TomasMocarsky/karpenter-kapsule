package guard

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const providerGroup = "autoscaling.pepecloud.io"

var (
	coreKinds   = []string{"NodePool", "NodePoolList", "NodeClaim", "NodeClaimList"}
	corePlurals = []string{"nodepools", "nodeclaims"}
)

func TestNoLocalNodePoolOrNodeClaimTypes(t *testing.T) {
	root := moduleRoot(t)
	banned := map[string]bool{"NodePool": true, "NodePoolList": true, "NodeClaim": true, "NodeClaimList": true}
	scanned := 0
	for _, dir := range []string{"api", "cmd", "internal"} {
		walkErr := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			scanned++
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.TYPE {
					continue
				}
				for _, spec := range gen.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && banned[ts.Name.Name] {
						t.Errorf("%s declares a local %s; use sigs.k8s.io/karpenter/pkg/apis/v1", path, ts.Name.Name)
					}
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walk %s: %v", dir, walkErr)
		}
	}
	if scanned == 0 {
		t.Fatal("no Go files scanned")
	}
}

func coreTypesInProviderGroup(node any, path string) []string {
	var hits []string
	switch n := node.(type) {
	case map[string]any:
		if grantsCoreTypes(n) || isCoreObject(n) || namesCoreType(n) {
			hits = append(hits, path)
		}
		for _, k := range slices.Sorted(maps.Keys(n)) {
			hits = append(hits, coreTypesInProviderGroup(n[k], path+"."+k)...)
		}
	case []any:
		for i, v := range n {
			hits = append(hits, coreTypesInProviderGroup(v, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return hits
}

func grantsCoreTypes(m map[string]any) bool {
	return slices.Contains(strs(m["apiGroups"]), providerGroup) &&
		slices.ContainsFunc(strs(m["resources"]), func(r string) bool {
			base, _, _ := strings.Cut(r, "/")
			return slices.Contains(corePlurals, base)
		})
}

func isCoreObject(m map[string]any) bool {
	return strings.HasPrefix(yamlString(m["apiVersion"]), providerGroup+"/") && slices.Contains(coreKinds, yamlString(m["kind"]))
}

func namesCoreType(m map[string]any) bool {
	if yamlString(m["group"]) != providerGroup && yamlString(m["apiGroup"]) != providerGroup {
		return false
	}
	names := yamlMap(m["names"])
	kinds := []string{yamlString(m["kind"]), yamlString(names["kind"]), yamlString(names["listKind"])}
	plurals := []string{yamlString(m["resource"]), yamlString(names["plural"])}
	return slices.ContainsFunc(kinds, func(k string) bool { return slices.Contains(coreKinds, k) }) ||
		slices.ContainsFunc(plurals, func(p string) bool { return slices.Contains(corePlurals, p) })
}

func yamlString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func yamlMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func strs(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestCoreTypeDetector(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want bool
	}{
		{name: "rbac rule", doc: "rules:\n- apiGroups: [autoscaling.pepecloud.io]\n  resources: [nodeclaims]\n  verbs: [get]\n", want: true},
		{name: "status subresource", doc: "rules:\n- apiGroups: [autoscaling.pepecloud.io]\n  resources: [nodepools/status]\n", want: true},
		{name: "finalizers subresource", doc: "rules:\n- apiGroups: [autoscaling.pepecloud.io]\n  resources: [nodeclaims/finalizers]\n", want: true},
		{name: "rule across groups", doc: "rules:\n- apiGroups: [karpenter.sh, autoscaling.pepecloud.io]\n  resources: [scalewaynodeclasses, nodepools]\n", want: true},
		{name: "webhook rule", doc: "webhooks:\n- rules:\n  - apiGroups: [autoscaling.pepecloud.io]\n    resources: [nodeclaims]\n", want: true},
		{name: "object", doc: "apiVersion: autoscaling.pepecloud.io/v1alpha1\nkind: NodePool\n", want: true},
		{name: "list object", doc: "apiVersion: autoscaling.pepecloud.io/v1\nkind: NodeClaimList\n", want: true},
		{name: "crd", doc: "kind: CustomResourceDefinition\nspec:\n  group: autoscaling.pepecloud.io\n  names:\n    plural: nodeclaims\n    kind: NodeClaim\n", want: true},
		{name: "kustomize target", doc: "patches:\n- target:\n    group: autoscaling.pepecloud.io\n    kind: NodePool\n", want: true},
		{name: "reference by apiGroup", doc: "ref:\n  apiGroup: autoscaling.pepecloud.io\n  kind: NodeClaim\n", want: true},
		{name: "core group rule", doc: "rules:\n- apiGroups: [karpenter.sh]\n  resources: [nodepools, nodeclaims, nodeclaims/status]\n", want: false},
		{name: "provider kinds", doc: "rules:\n- apiGroups: [autoscaling.pepecloud.io]\n  resources: [scalewaynodeclasses, scalewaynodeclasses/status]\n", want: false},
		{name: "core object", doc: "apiVersion: karpenter.sh/v1\nkind: NodePool\n", want: false},
		{name: "provider crd", doc: "spec:\n  group: autoscaling.pepecloud.io\n  names:\n    plural: scalewaynodeclasses\n    kind: ScalewayNodeClass\n", want: false},
		{name: "core types in prose only", doc: "description: nodepools and nodeclaims live in karpenter.sh, not autoscaling.pepecloud.io\n", want: false},
		{name: "no rules", doc: "rules: []\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc any
			if err := yaml.Unmarshal([]byte(tc.doc), &doc); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			hits := coreTypesInProviderGroup(doc, "")
			if got := len(hits) > 0; got != tc.want {
				t.Fatalf("detector = %v at %v, want %v", got, hits, tc.want)
			}
		})
	}
}

func TestConfigNamesNoCoreTypesInTheProviderGroup(t *testing.T) {
	root := moduleRoot(t)
	docs := 0
	walkErr := filepath.WalkDir(filepath.Join(root, "config"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
		for n := 0; ; n++ {
			raw, err := reader.Read()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("%s document %d: %w", path, n, err)
			}
			var doc any
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				return fmt.Errorf("%s document %d: %w", path, n, err)
			}
			if doc != nil {
				docs++
			}
			for _, hit := range coreTypesInProviderGroup(doc, "") {
				t.Errorf("%s document %d at %q names nodepools or nodeclaims in %s; they are core karpenter.sh types", path, n, hit, providerGroup)
			}
		}
	})
	if walkErr != nil {
		t.Fatalf("walk config: %v", walkErr)
	}
	if docs == 0 {
		t.Fatal("no config YAML documents read")
	}
}
