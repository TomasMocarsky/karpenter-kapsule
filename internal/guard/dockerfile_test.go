package guard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/version"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	goLine       = regexp.MustCompile(`(?m)^go\s+(\d+\.\d+(?:\.\d+)?)\s*$`)
	tagVersion   = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)(?:-[a-z0-9.]+)?$`)
	sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func dockerfileProblems(dockerfile, gomod string, isMain func(dir string) bool) []string {
	m := goLine.FindStringSubmatch(gomod)
	if m == nil {
		return []string{"go.mod has no go line"}
	}
	floor := "go" + m[1]
	var problems, stages []string
	builders, builds := 0, 0
	for line := range strings.SplitSeq(strings.ReplaceAll(dockerfile, "\\\n", " "), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			args := slices.DeleteFunc(fields[1:], func(f string) bool { return strings.HasPrefix(f, "--") })
			named := len(args) == 3 && strings.EqualFold(args[1], "AS")
			if len(args) != 1 && !named {
				problems = append(problems, fmt.Sprintf("cannot read %q", line))
				continue
			}
			if !pinned(args[0], stages) {
				problems = append(problems, fmt.Sprintf("image %s is not pinned by a sha256 digest", args[0]))
			}
			if !named {
				continue
			}
			stages = append(stages, strings.ToLower(args[2]))
			if args[2] != "builder" {
				continue
			}
			builders++
			ref, _, _ := strings.Cut(args[0], "@")
			name, tag, _ := strings.Cut(ref, ":")
			v := tagVersion.FindStringSubmatch(tag)
			switch {
			case name != "golang":
				problems = append(problems, fmt.Sprintf("builder %s is not the golang image", args[0]))
			case len(v) < 2 || version.Compare("go"+v[1], floor) < 0:
				problems = append(problems, fmt.Sprintf("builder %s is older than the go.mod floor %s", args[0], floor))
			}
		case "COPY":
			for _, field := range fields[1:] {
				if image, ok := strings.CutPrefix(field, "--from="); ok && !pinned(image, stages) {
					problems = append(problems, fmt.Sprintf("files come from %s, which is no earlier stage and not pinned by a sha256 digest", image))
				}
			}
		case "RUN":
			at := slices.Index(fields, "build")
			if at < 1 || fields[at-1] != "go" {
				continue
			}
			builds++
			target := fields[len(fields)-1]
			if !strings.HasPrefix(target, "./") || !isMain(strings.TrimPrefix(target, "./")) {
				problems = append(problems, fmt.Sprintf("go build target %s is not a main package directory of the module", target))
			}
		}
	}
	if builders != 1 {
		problems = append(problems, fmt.Sprintf("found %d golang builder stages, want 1", builders))
	}
	if builds != 1 {
		problems = append(problems, fmt.Sprintf("found %d go build commands, want 1", builds))
	}
	return problems
}

func pinned(image string, stages []string) bool {
	_, digest, _ := strings.Cut(image, "@")
	return sha256Digest.MatchString(digest) || slices.Contains(stages, strings.ToLower(image))
}

func isMainPackage(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil || file.Name.Name != "main" {
			return false
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "main" {
				return true
			}
		}
	}
	return false
}

func TestDockerfileChecker(t *testing.T) {
	const gomod = "module m\n\ngo 1.26.12\n"
	const pin = "@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a"
	const build = "RUN CGO_ENABLED=0 go build -trimpath -o manager ./cmd/controller\n"
	const base = "gcr.io/distroless/static:nonroot"
	const runtime = "FROM " + base + pin + "\n"
	const built = "FROM golang:1.27.5" + pin + " AS builder\n" + build
	isMain := func(dir string) bool { return dir == "cmd/controller" }
	cases := []struct {
		name, dockerfile string
		want             int
	}{
		{name: "pinned builder at the floor", dockerfile: "FROM golang:1.26.12" + pin + " AS builder\n" + build + runtime, want: 0},
		{name: "pinned newer builder", dockerfile: "FROM golang:1.27.5" + pin + " AS builder\n" + build + runtime, want: 0},
		{name: "pinned alpine minor tag", dockerfile: "FROM golang:1.27-alpine" + pin + " AS builder\n" + build + runtime, want: 0},
		{name: "continued build line", dockerfile: "FROM golang:1.27.5" + pin + " AS builder\nRUN CGO_ENABLED=0 \\\n    go build -o manager ./cmd/controller\n" + runtime, want: 0},
		{name: "old builder", dockerfile: "FROM golang:1.25" + pin + " AS builder\n" + build + runtime, want: 1},
		{name: "builder below the patch floor", dockerfile: "FROM golang:1.26.11" + pin + " AS builder\n" + build + runtime, want: 1},
		{name: "unpinned builder", dockerfile: "FROM golang:1.27.5 AS builder\n" + build + runtime, want: 1},
		{name: "short digest", dockerfile: "FROM golang:1.27.5@sha256:3e9f AS builder\n" + build + runtime, want: 1},
		{name: "latest builder", dockerfile: "FROM golang:latest" + pin + " AS builder\n" + build + runtime, want: 1},
		{name: "other builder image", dockerfile: "FROM example/golang:1.27.5" + pin + " AS builder\n" + build + runtime, want: 1},
		{name: "deleted main file", dockerfile: "FROM golang:1.27.5" + pin + " AS builder\nRUN go build -a -o manager cmd/main.go\n" + runtime, want: 1},
		{name: "other directory", dockerfile: "FROM golang:1.27.5" + pin + " AS builder\nRUN go build -o manager ./cmd/other\n" + runtime, want: 1},
		{name: "no builder stage", dockerfile: build + runtime, want: 1},
		{name: "no build", dockerfile: "FROM golang:1.27.5" + pin + " AS builder\n" + runtime, want: 1},
		{name: "unpinned runtime", dockerfile: built + "FROM " + base + "\n", want: 1},
		{name: "runtime with a short digest", dockerfile: built + "FROM " + base + "@sha256:3e9f\n", want: 1},
		{name: "unpinned named runtime", dockerfile: built + "from " + base + " as runtime\n", want: 1},
		{name: "unpinned runtime for a platform", dockerfile: built + "FROM --platform=linux/amd64 " + base + "\n", want: 1},
		{name: "runtime from a build argument", dockerfile: "ARG BASE=" + base + "\n" + built + "FROM ${BASE}\n", want: 1},
		{name: "unpinned image between the stages", dockerfile: built + "FROM busybox:1.37 AS tools\n" + runtime, want: 1},
		{name: "file from an unpinned image", dockerfile: built + runtime + "COPY --from=busybox:1.37 /bin/busybox /busybox\n", want: 1},
		{name: "stage used before it exists", dockerfile: "FROM tools\nFROM busybox:1.37" + pin + " AS tools\n" + built + runtime, want: 1},
		{name: "pinned images for a platform", dockerfile: "FROM --platform=$BUILDPLATFORM golang:1.27.5" + pin + " AS builder\n" + build + "FROM --platform=linux/amd64 " + base + pin + "\n", want: 0},
		{name: "earlier stages", dockerfile: built + "FROM " + base + pin + " AS Base\nFROM base\nCOPY --from=builder /workspace/manager .\n", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dockerfileProblems(tc.dockerfile, gomod, isMain); len(got) != tc.want {
				t.Fatalf("problems = %q, want %d", got, tc.want)
			}
		})
	}
}

func TestDockerfileBuildsTheControllerWithAPinnedBuilder(t *testing.T) {
	root := moduleRoot(t)
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	isMain := func(dir string) bool { return isMainPackage(filepath.Join(root, filepath.FromSlash(dir))) }
	for _, problem := range dockerfileProblems(string(dockerfile), string(gomod), isMain) {
		t.Error(problem)
	}
}
