package testenv_test

import (
	"errors"
	"testing"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

func TestNewestAssetsComparesVersionsNotStrings(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{name: "two-digit patch", paths: []string{"/k8s/1.36.10-linux-arm64", "/k8s/1.36.2-linux-arm64"}, want: "/k8s/1.36.10-linux-arm64"},
		{name: "two-digit minor", paths: []string{"/k8s/1.9.0-linux-arm64", "/k8s/1.36.0-linux-arm64"}, want: "/k8s/1.36.0-linux-arm64"},
		{name: "glob order reversed", paths: []string{"/k8s/1.36.2-linux-amd64", "/k8s/1.36.10-linux-amd64", "/k8s/1.35.9-linux-amd64"}, want: "/k8s/1.36.10-linux-amd64"},
		{name: "unparsable name skipped", paths: []string{"/k8s/latest-linux-arm64", "/k8s/1.36.2-linux-arm64"}, want: "/k8s/1.36.2-linux-arm64"},
		{name: "single", paths: []string{"/k8s/1.36.2-linux-arm64"}, want: "/k8s/1.36.2-linux-arm64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := testenv.NewestAssets(tc.paths)
			if err != nil || got != tc.want {
				t.Fatalf("NewestAssets(%q) = %q, %v; want %q", tc.paths, got, err, tc.want)
			}
		})
	}
}

func TestNewestAssetsNeedsAVersionedDirectory(t *testing.T) {
	for _, paths := range [][]string{nil, {"/k8s/latest-linux-arm64"}} {
		if got, err := testenv.NewestAssets(paths); !errors.Is(err, testenv.ErrNoAssets) || got != "" {
			t.Fatalf("NewestAssets(%q) = %q, %v; want ErrNoAssets", paths, got, err)
		}
	}
}
