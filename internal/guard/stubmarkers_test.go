package guard

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var stubMarkers = []*regexp.Regexp{
	regexp.MustCompile(`(?i)//\s*your (code|tests) here`),
	regexp.MustCompile(`(?i)//\s*todo(\([^)]*\))?:\s*implement\b`),
	regexp.MustCompile(`(?i)panic\(\s*"not implemented"\s*\)`),
}

func isStubMarker(line string) bool {
	for _, marker := range stubMarkers {
		if marker.MatchString(line) {
			return true
		}
	}
	return false
}

func TestStubMarkerPatterns(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{line: "\t// YOUR " + "CODE HERE", want: true},
		{line: "\t// your " + "tests here", want: true},
		{line: "// TODO: " + "implement", want: true},
		{line: "// TODO(user): " + "implement the reconcile loop", want: true},
		{line: "\tpanic(\"not " + "implemented\")", want: true},
		{line: "\t// TODO(user): your logic here", want: false},
		{line: "\treturn nil, cloudprovider.NewNodeClaimNotFoundError(err)", want: false},
		{line: "func implementation() {}", want: false},
	}
	for _, tc := range cases {
		if got := isStubMarker(tc.line); got != tc.want {
			t.Errorf("isStubMarker(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestShippedCodeHasNoStubMarkers(t *testing.T) {
	root := moduleRoot(t)
	scanned := 0
	for _, dir := range []string{"api", "cmd", "internal"} {
		walkErr := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			scanned++
			for i, line := range strings.Split(string(data), "\n") {
				if isStubMarker(line) {
					t.Errorf("%s:%d: stub marker: %s", rel, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walk %s: %v", dir, walkErr)
		}
	}
	if scanned == 0 {
		t.Fatal("no Go files scanned under api, cmd and internal")
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above %s", dir)
		}
		dir = parent
	}
}
