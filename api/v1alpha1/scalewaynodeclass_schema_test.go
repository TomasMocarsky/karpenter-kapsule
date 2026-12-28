package v1alpha1_test

import (
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/awslabs/operatorpkg/status"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/providerid"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

var _ status.Object = &v1alpha1.ScalewayNodeClass{}

func loadSchema(t *testing.T) (*apiextensionsv1.CustomResourceDefinition, apiextensionsv1.JSONSchemaProps) {
	t.Helper()
	crd, err := testenv.ScalewayNodeClassCRD()
	if err != nil {
		t.Fatalf("load CRD: %v", err)
	}
	if len(crd.Spec.Versions) != 1 || crd.Spec.Versions[0].Name != "v1alpha1" || crd.Spec.Versions[0].Schema == nil {
		t.Fatalf("CRD versions = %+v, want one v1alpha1 with a schema", crd.Spec.Versions)
	}
	return crd, *crd.Spec.Versions[0].Schema.OpenAPIV3Schema
}

func TestCRDIsClusterScopedInTheProviderGroup(t *testing.T) {
	crd, _ := loadSchema(t)
	if crd.Spec.Group != "autoscaling.pepecloud.io" || crd.Spec.Names.Kind != "ScalewayNodeClass" || crd.Spec.Names.Plural != "scalewaynodeclasses" {
		t.Fatalf("CRD names = %s %s %s", crd.Spec.Group, crd.Spec.Names.Kind, crd.Spec.Names.Plural)
	}
	if crd.Spec.Scope != apiextensionsv1.ClusterScoped {
		t.Fatalf("CRD scope = %s, want Cluster", crd.Spec.Scope)
	}
	if crd.Spec.Versions[0].Subresources == nil || crd.Spec.Versions[0].Subresources.Status == nil {
		t.Fatal("CRD has no status subresource")
	}
}

func TestSchemaHasNoCredentialFields(t *testing.T) {
	_, schema := loadSchema(t)
	banned := regexp.MustCompile(`(?i)key|secret|token|password|credential`)
	var names []string
	walk(&schema, "", func(path string, _ *apiextensionsv1.JSONSchemaProps) {
		names = append(names, path)
		last := path[strings.LastIndex(path, ".")+1:]
		if banned.MatchString(last) {
			t.Errorf("schema field %s looks like a credential", path)
		}
	})
	if len(names) < 10 {
		t.Fatalf("walked %d fields, the schema walk is broken: %v", len(names), names)
	}
}

func TestEveryStringFieldIsBounded(t *testing.T) {
	_, schema := loadSchema(t)
	spec, ok := schema.Properties["spec"]
	if !ok {
		t.Fatal("schema has no spec")
	}
	var checked []string
	walk(&spec, "spec", func(path string, p *apiextensionsv1.JSONSchemaProps) {
		switch p.Type {
		case "string":
			checked = append(checked, path)
			if len(p.Enum) == 0 && (p.MaxLength == nil || p.Pattern == "") {
				t.Errorf("%s has no enum and lacks a maxLength or a pattern", path)
			}
		case "array":
			if p.MaxItems == nil {
				t.Errorf("%s has no maxItems", path)
			}
		case "integer":
			if p.Minimum == nil || p.Maximum == nil {
				t.Errorf("%s has no minimum or maximum", path)
			}
		}
	})
	sort.Strings(checked)
	want := []string{"spec.bootstrap.type", "spec.image", "spec.privateNetworkID", "spec.securityGroupID", "spec.tags[]", "spec.zone"}
	if !reflect.DeepEqual(checked, want) {
		t.Fatalf("string fields = %v, want %v", checked, want)
	}
}

func TestSpecFields(t *testing.T) {
	_, schema := loadSchema(t)
	spec := schema.Properties["spec"]
	var got []string
	for name := range spec.Properties {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"bootstrap", "image", "privateNetworkID", "publicIP", "rootVolume", "securityGroupID", "tags", "zone"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("spec fields = %v, want %v", got, want)
	}
	required := append([]string(nil), spec.Required...)
	sort.Strings(required)
	if !reflect.DeepEqual(required, []string{"image", "privateNetworkID", "securityGroupID", "zone"}) {
		t.Fatalf("spec required = %v, want image, privateNetworkID, securityGroupID, zone", required)
	}
	if !reflect.DeepEqual(schema.Required, []string{"spec"}) {
		t.Fatalf("top-level required = %v, want spec", schema.Required)
	}
}

func TestStatusConditionsDriveReady(t *testing.T) {
	nc := &v1alpha1.ScalewayNodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default", Generation: 3}}
	root := nc.StatusConditions().Root()
	if root == nil || root.Type != status.ConditionReady || !root.IsUnknown() {
		t.Fatalf("root of a new NodeClass = %+v, want Ready Unknown", root)
	}
	nc.StatusConditions().SetTrue(status.ConditionReady)
	conditions := nc.GetConditions()
	if len(conditions) != 1 || conditions[0].Type != status.ConditionReady || conditions[0].Status != metav1.ConditionTrue || conditions[0].ObservedGeneration != 3 {
		t.Fatalf("conditions after SetTrue = %+v, want one Ready True at generation 3", conditions)
	}
	if !reflect.DeepEqual(nc.Status.Conditions, conditions) {
		t.Fatalf("GetConditions = %+v, want status.conditions %+v", conditions, nc.Status.Conditions)
	}
	other := &v1alpha1.ScalewayNodeClass{}
	other.SetConditions(conditions)
	if !reflect.DeepEqual(other.Status.Conditions, conditions) || !other.StatusConditions().Root().IsTrue() {
		t.Fatalf("SetConditions did not store %+v", conditions)
	}
	nc.StatusConditions().SetFalse(status.ConditionReady, "SecurityGroupNotFound", "security group missing")
	if r := nc.StatusConditions().Root(); !r.IsFalse() || r.Reason != "SecurityGroupNotFound" {
		t.Fatalf("root after SetFalse = %+v", r)
	}
}

func walk(p *apiextensionsv1.JSONSchemaProps, path string, visit func(string, *apiextensionsv1.JSONSchemaProps)) {
	for name := range p.Properties {
		child := p.Properties[name]
		childPath := name
		if path != "" {
			childPath = path + "." + name
		}
		visit(childPath, &child)
		walk(&child, childPath, visit)
	}
	if p.Items != nil && p.Items.Schema != nil {
		visit(path+"[]", p.Items.Schema)
		walk(p.Items.Schema, path+"[]", visit)
	}
}

func TestZonePatternIsTheProviderIDZonePattern(t *testing.T) {
	_, schema := loadSchema(t)
	zone, ok := schema.Properties["spec"].Properties["zone"]
	if !ok {
		t.Fatal("schema has no spec.zone")
	}
	if zone.Pattern != providerid.ZonePattern {
		t.Fatalf("CRD spec.zone pattern %q differs from the providerID codec's %q: a zone one admits would be refused by the other", zone.Pattern, providerid.ZonePattern)
	}
}
