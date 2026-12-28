package ownership

import (
	"strings"
	"testing"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

func TestCheckClassTagAnswersAsTheCRD(t *testing.T) {
	crd, err := testenv.ScalewayNodeClassCRD()
	if err != nil {
		t.Fatalf("load CRD: %v", err)
	}
	tags := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["tags"]
	if tags.Items == nil || tags.Items.Schema == nil || len(tags.XValidations) != 1 {
		t.Fatalf("CRD spec.tags = %+v, want a typed list with one rule", tags)
	}
	tag := tags.Items.Schema
	if tag.Pattern != TagPattern || tag.MaxLength == nil || *tag.MaxLength != TagMaxLength {
		t.Errorf("CRD tag pattern %q with maxLength %v, want CheckClassTag's %q with %d", tag.Pattern, tag.MaxLength, TagPattern, TagMaxLength)
	}
	terms := make([]string, len(reservedPrefixes))
	for i, prefix := range reservedPrefixes {
		terms[i] = "!t.startsWith('" + prefix + "')"
	}
	if got, want := tags.XValidations[0].Rule, "self.all(t, "+strings.Join(terms, " && ")+")"; got != want {
		t.Errorf("CRD tag rule = %s\nwant the prefixes CheckClassTag refuses: %s", got, want)
	}
}
