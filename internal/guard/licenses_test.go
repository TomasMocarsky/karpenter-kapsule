package guard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const licensesFile = "THIRD_PARTY_LICENSES.txt"

var (
	licenseName   = regexp.MustCompile(`(?i)^(licen[sc]e|copying|notice)([-._][a-z0-9.-]+)?$`)
	noticeName    = regexp.MustCompile(`(?i)^notice`)
	licenseKinds  = regexp.MustCompile(`Apache License|Redistribution and use in source and binary forms|Permission is hereby granted, free of charge|Permission to use, copy, modify, and/or distribute`)
	licenseBanned = regexp.MustCompile(`GNU (Lesser |Library |Affero )?General Public License|GNU GENERAL PUBLIC|GNU LESSER|GNU AFFERO|Mozilla Public License|Business Source License|Server Side Public License|Commons Clause|Elastic License`)
	spaces        = regexp.MustCompile(`\s+`)
)

func licenseProblem(text string) string {
	plain := spaces.ReplaceAllString(text, " ")
	if found := licenseBanned.FindString(plain); found != "" {
		return "is under the " + found
	}
	if !licenseKinds.MatchString(plain) {
		return "has a license that nobody has checked"
	}
	return ""
}

type listed struct {
	ImportPath string
	Dir        string
	Standard   bool
	Module     *struct {
		Path, Version, Dir string
		Main               bool
	}
}

func shippedPackages(t *testing.T, root string) []listed {
	t.Helper()
	var all []listed
	for _, arch := range []string{"amd64", "arm64"} {
		cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-json=ImportPath,Dir,Standard,Module", "./cmd/controller")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("list the packages for %s: %v", arch, err)
		}
		for decoder := json.NewDecoder(strings.NewReader(string(out))); ; {
			var p listed
			err := decoder.Decode(&p)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read the packages for %s: %v", arch, err)
			}
			all = append(all, p)
		}
	}
	return all
}

func licensesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	var paths []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && filepath.Ext(entry.Name()) != ".go" && licenseName.MatchString(entry.Name()) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

func thirdPartyLicenses(t *testing.T, root string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("find Go: %v", err)
	}
	texts := map[string]string{}
	add := func(title, path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read a license: %v", err)
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n"))
		if !noticeName.MatchString(filepath.Base(path)) {
			if problem := licenseProblem(text); problem != "" {
				t.Errorf("%s %s", title, problem)
			}
		}
		texts[title] = text
	}
	add("Go standard library - LICENSE", filepath.Join(strings.TrimSpace(string(out)), "LICENSE"))
	for _, p := range shippedPackages(t, root) {
		if p.Standard || p.Module == nil || p.Module.Main {
			continue
		}
		found := false
		for dir := p.Dir; strings.HasPrefix(dir, p.Module.Dir); dir = filepath.Dir(dir) {
			paths, err := licensesIn(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				found = found || !noticeName.MatchString(filepath.Base(path))
				rel, err := filepath.Rel(p.Module.Dir, path)
				if err != nil {
					t.Fatal(err)
				}
				add(p.Module.Path+" "+p.Module.Version+" - "+filepath.ToSlash(rel), path)
			}
		}
		if !found {
			t.Errorf("%s has no license", p.ImportPath)
		}
	}
	titles := make([]string, 0, len(texts))
	for title := range texts {
		titles = append(titles, title)
	}
	slices.Sort(titles)
	var b strings.Builder
	b.WriteString("Karpenter for Scaleway Kapsule contains the software below, under these licenses.\n")
	line := strings.Repeat("=", 80)
	for _, title := range titles {
		fmt.Fprintf(&b, "\n%s\n%s\n%s\n\n%s\n", line, title, line, texts[title])
	}
	return b.String()
}

func TestLicenseProblem(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		ok   bool
	}{
		"apache":              {"Apache License\nVersion 2.0", true},
		"mit":                 {"Permission is hereby granted, free of\ncharge, to any person", true},
		"bsd":                 {"Redistribution and use in source and\n   binary forms", true},
		"isc":                 {"Permission to use, copy, modify, and/or distribute this software", true},
		"mpl":                 {"Mozilla Public License Version 2.0", false},
		"gpl":                 {"GNU GENERAL PUBLIC LICENSE", false},
		"apache with a catch": {"Apache License\n\nCommons Clause", false},
		"unknown":             {"All rights reserved.", false},
		"empty":               {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := licenseProblem(tc.text); (got == "") != tc.ok {
				t.Errorf("problem = %q, want ok = %v", got, tc.ok)
			}
		})
	}
}

func TestTheThirdPartyLicensesAreComplete(t *testing.T) {
	root := moduleRoot(t)
	path := filepath.Join(root, licensesFile)
	want := thirdPartyLicenses(t, root)
	if os.Getenv("UPDATE_LICENSES") != "" && !t.Failed() {
		if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
			t.Fatalf("write the licenses: %v", err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the licenses: %v; run make licenses", err)
	}
	if string(got) != want {
		t.Errorf("%s is out of date: run make licenses", licensesFile)
	}
}

func TestTheImageCarriesTheLicenses(t *testing.T) {
	root := moduleRoot(t)
	for name, want := range map[string]string{"Dockerfile": "\nCOPY LICENSE " + licensesFile + " ./\n", ".dockerignore": "\n!LICENSE\n!" + licensesFile + "\n"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if _, last, _ := strings.Cut(string(data), "distroless"); name == "Dockerfile" && !strings.Contains(last, want) || !strings.Contains(string(data), want) {
			t.Errorf("%s does not have %q", name, want)
		}
	}
}
