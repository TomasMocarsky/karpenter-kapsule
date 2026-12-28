package options_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
)

const clusterID = "3e1c5a52-0b1d-4f0e-8c55-6a1f2b3c4d5e"

func TestTheBackendDecidesWhichSettingsAreNeeded(t *testing.T) {
	cleanEnv(t)
	t.Setenv("CLUSTER_NAME", "prod")
	kapsule := func(args ...string) []string {
		return append([]string{"--backend=kapsule", "--credentials-dir=/etc/scaleway", "--cluster-id=" + clusterID, "--region=fr-par"}, args...)
	}
	selfManaged := func(args ...string) []string {
		return append([]string{"--backend=self-managed", "--credentials-dir=/etc/scaleway"}, args...)
	}
	cases := []struct {
		name string
		args []string
		want error
	}{
		{name: "kapsule", args: kapsule()},
		{name: "self-managed", args: selfManaged()},
		{name: "no backend", args: selfManaged("--backend="), want: options.ErrBackend},
		{name: "no backend, kapsule settings", args: []string{"--credentials-dir=/etc/scaleway", "--cluster-id=" + clusterID, "--region=fr-par"}, want: options.ErrBackend},
		{name: "unknown backend", args: kapsule("--backend=kosmos"), want: options.ErrBackend},
		{name: "backend in another case", args: kapsule("--backend=Kapsule"), want: options.ErrBackend},
		{name: "kapsule without a cluster", args: kapsule("--cluster-id="), want: options.ErrClusterID},
		{name: "cluster ID with its region", args: kapsule("--cluster-id=fr-par/" + clusterID), want: options.ErrClusterID},
		{name: "cluster ID in upper case", args: kapsule("--cluster-id=" + strings.ToUpper(clusterID)), want: options.ErrClusterID},
		{name: "cluster ID with a tail", args: kapsule("--cluster-id=" + clusterID + "\n"), want: options.ErrClusterID},
		{name: "kapsule without a region", args: kapsule("--region="), want: options.ErrRegion},
		{name: "a zone as region", args: kapsule("--region=fr-par-1"), want: options.ErrRegion},
		{name: "region with a path", args: kapsule("--region=fr-par/../x"), want: options.ErrRegion},
		{name: "cluster ID on self-managed", args: selfManaged("--cluster-id=" + clusterID), want: options.ErrKapsuleOnly},
		{name: "region on self-managed", args: selfManaged("--region=fr-par"), want: options.ErrKapsuleOnly},
		{name: "no key folder", args: kapsule("--credentials-dir="), want: options.ErrCredentialsDir},
		{name: "relative key folder", args: kapsule("--credentials-dir=keys"), want: options.ErrCredentialsDir},
		{name: "no key folder on self-managed", args: selfManaged("--credentials-dir="), want: options.ErrCredentialsDir},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseRaw(tc.args...); !errors.Is(err, tc.want) {
				t.Fatalf("Parse(%q) = %v, want %v", tc.args, err, tc.want)
			}
		})
	}
	o, err := parseRaw(kapsule()...)
	if err != nil || o.Backend != options.BackendKapsule || o.ClusterID != clusterID || o.Region != "fr-par" || o.CredentialsDir != "/etc/scaleway" {
		t.Fatalf("Parse = %+v, %v; want every setting stored", o, err)
	}
}
