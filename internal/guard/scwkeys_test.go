package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	scwPackage    = "github.com/scaleway/scaleway-sdk-go/scw"
	loggerPackage = "github.com/scaleway/scaleway-sdk-go/logger"
)

var (
	keyLoaders = regexp.MustCompile(`^(LoadEnvProfile|LoadConfig\w*|MustLoadConfig\w*|WithEnv|WithProfile|WithInsecure|GetConfigPath|GetScwConfigDir|Scw\w+)$`)
	envNames   = regexp.MustCompile(`\b(SCW|SCALEWAY)_[A-Z0-9_]*`)
	allowedEnv = map[string][]string{
		"internal/operator/options/options.go": {"SCW_DEBUG", "SCALEWAY_FEATURE_GATES", "SCALEWAY_PROJECT_ID"},
		"internal/credentials/credentials.go":  {"SCW_ACCESS_KEY", "SCW_SECRET_KEY"},
	}
)

func keyLoading(rel, src string) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var found []string
	local := map[string]bool{}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if path == loggerPackage {
			found = append(found, fset.Position(imp.Pos()).String()+" import of the SDK logger, which can print request bodies")
		}
		if err != nil || path != scwPackage {
			continue
		}
		alias := "scw"
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		if alias == "." {
			found = append(found, fset.Position(imp.Pos()).String()+" dot-import of scw")
		}
		local[alias] = true
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && local[id.Name] && keyLoaders.MatchString(x.Sel.Name) {
				found = append(found, fset.Position(x.Pos()).String()+" "+id.Name+"."+x.Sel.Name)
			}
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(x.Value)
			if err != nil {
				value = x.Value
			}
			for _, name := range envNames.FindAllString(value, -1) {
				if !slices.Contains(allowedEnv[rel], name) {
					found = append(found, fset.Position(x.Pos()).String()+" "+strconv.Quote(name))
				}
			}
		}
		return true
	})
	return found, nil
}

func TestKeyLoadingDetector(t *testing.T) {
	const options = "internal/operator/options/options.go"
	cases := []struct {
		name string
		rel  string
		src  string
		want int
	}{
		{"env option", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _ = scw.WithEnv()`, 1},
		{"config file", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; func f() { scw.LoadConfig(); scw.MustLoadConfig(); scw.LoadConfigFromPath("x") }`, 3},
		{"profile", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _ = scw.WithProfile(nil)`, 1},
		{"env profile", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _ = scw.LoadEnvProfile()`, 1},
		{"config path helpers", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _, _ = scw.GetConfigPath(), scw.GetScwConfigDir`, 2},
		{"env name constants", "case.go", `package p; import ("os"; "github.com/scaleway/scaleway-sdk-go/scw"); var _, _ = os.Getenv(scw.ScwSecretKeyEnv), os.Getenv(scw.ScwAccessKeyEnv)`, 2},
		{"aliased import", "case.go", `package p; import sdk "github.com/scaleway/scaleway-sdk-go/scw"; var _ = sdk.WithEnv()`, 1},
		{"dot import", "case.go", `package p; import . "github.com/scaleway/scaleway-sdk-go/scw"; var _ = NewClient`, 1},
		{"env variable", "case.go", `package p; import "os"; var _ = os.Getenv("SCW_SECRET_KEY")`, 1},
		{"config path variable", "case.go", `package p; import "os"; var _ = os.Getenv("SCW_CONFIG_PATH")`, 1},
		{"legacy token variable", "case.go", `package p; import "os"; var _ = os.Getenv("SCW_TOKEN")`, 1},
		{"terraform variables", "case.go", `package p; var _ = []string{"SCALEWAY_ACCESS_KEY", "SCALEWAY_SECRET_KEY", "SCALEWAY_TOKEN"}`, 3},
		{"raw string", "case.go", "package p; import \"os\"; var _ = os.Getenv(`SCW_ACCESS_KEY`)", 1},
		{"name inside a sentence", "case.go", `package p; var _ = "export SCW_SECRET_KEY first"`, 1},
		{"debug variable outside options", "case.go", `package p; import "os"; var _ = os.Getenv("SCW_DEBUG")`, 1},
		{"feature gates outside options", "case.go", `package p; var _ = "SCALEWAY_FEATURE_GATES"`, 1},
		{"debug variable in options", options, `package p; const debugEnv = "SCW_DEBUG"`, 0},
		{"feature gates in options", options, `package p; var _ = "SCALEWAY_FEATURE_GATES"`, 0},
		{"project in options", options, `package p; var _ = "SCALEWAY_PROJECT_ID"`, 0},
		{"project outside options", "case.go", `package p; var _ = "SCALEWAY_PROJECT_ID"`, 1},
		{"SDK default project in options", options, `package p; var _ = "SCW_DEFAULT_PROJECT_ID"`, 1},
		{"key variable in options", options, `package p; var _ = "SCW_DEBUG or SCW_SECRET_KEY"`, 1},
		{"SDK debug mode", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/logger"; func f() { logger.EnableDebugMode() }`, 1},
		{"SDK logger replaced", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/logger"; func f() { logger.SetLogger(nil) }`, 1},
		{"SDK logger at debug level", "case.go", `package p; import l "github.com/scaleway/scaleway-sdk-go/logger"; func f() { l.DefaultLogger.Init(nil, l.LogLevelDebug) }`, 1},
		{"SDK logger dot import", options, `package p; import . "github.com/scaleway/scaleway-sdk-go/logger"; func f() { EnableDebugMode() }`, 1},
		{"no TLS check", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _ = scw.WithInsecure()`, 1},
		{"no TLS check, aliased", "case.go", `package p; import sdk "github.com/scaleway/scaleway-sdk-go/scw"; var off = sdk.WithInsecure`, 1},
		{"another logger", "case.go", `package p; import "example.org/logger"; func f() { logger.EnableDebugMode() }`, 0},
		{"explicit keys", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _ = scw.WithAuth("a", "b")`, 0},
		{"request options", "case.go", `package p; import "github.com/scaleway/scaleway-sdk-go/scw"; var _, _, _ = scw.WithContext(nil), scw.WithAllPages(), scw.ZoneFrPar1`, 0},
		{"other package", "case.go", `package p; type t struct{}; func (t) WithEnv() int { return 0 }; var scw t; var _ = scw.WithEnv()`, 0},
		{"other env names", "case.go", `package p; var _ = []string{"CLUSTER_NAME", "MY_SCW_TOKEN", "scw_token"}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, err := keyLoading(tc.rel, tc.src)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if len(found) != tc.want {
				t.Fatalf("found %v, want %d hits", found, tc.want)
			}
		})
	}
}

func TestShippedCodeReadsNoScalewayKeysFromEnvOrConfig(t *testing.T) {
	root := moduleRoot(t)
	scanned := 0
	for _, dir := range []string{"api", "cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			found, err := keyLoading(filepath.ToSlash(rel), string(src))
			if err != nil {
				return err
			}
			scanned++
			for _, hit := range found {
				t.Errorf("keys must come from the key files only, and no request may be printed or sent without a TLS check: %s", hit)
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if scanned < 5 {
		t.Fatalf("scanned %d files, the walk is broken", scanned)
	}
}
