package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var usedMods = map[string]bool{
	"github.com/felixge/httpsnoop": true,
	"github.com/google/uuid":       true,
	"golang.org/x/sys":             true,
	// github.com/unused/pkg intentionally absent
}

func TestAnnotateLine(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{
			name: "not indirect - unchanged",
			line: "\tgithub.com/foo/bar v1.2.3",
			want: "\tgithub.com/foo/bar v1.2.3",
		},
		{
			name: "other comment - unchanged",
			line: "\tgithub.com/foo/bar v1.2.3 // some other comment",
			want: "\tgithub.com/foo/bar v1.2.3 // some other comment",
		},
		{
			name: "indirect - used, no annotation added",
			line: "\tgithub.com/felixge/httpsnoop v1.0.4 // indirect",
			want: "\tgithub.com/felixge/httpsnoop v1.0.4 // indirect",
		},
		{
			name: "indirect - unused, gets annotation",
			line: "\tgithub.com/unused/pkg v0.1.0 // indirect",
			want: "\tgithub.com/unused/pkg v0.1.0 // indirect; unused",
		},
		{
			name: "idempotent - unused stays unused",
			line: "\tgithub.com/unused/pkg v0.1.0 // indirect; unused",
			want: "\tgithub.com/unused/pkg v0.1.0 // indirect; unused",
		},
		{
			name: "idempotent - used dep loses prior unused annotation",
			line: "\tgithub.com/felixge/httpsnoop v1.0.4 // indirect; unused",
			want: "\tgithub.com/felixge/httpsnoop v1.0.4 // indirect",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := annotateLine(tc.line, usedMods)
			if got != tc.want {
				t.Errorf("\ngot:  %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestAnnotateGoMod(t *testing.T) {
	input := `module example.com/myapp

go 1.22.0

require (
	github.com/felixge/httpsnoop v1.0.4
	github.com/google/uuid v1.6.0
)

require (
	github.com/felixge/httpsnoop v1.0.4 // indirect
	github.com/unused/pkg v0.1.0 // indirect
	golang.org/x/sys v0.39.0 // indirect
)
`

	want := `module example.com/myapp

go 1.22.0

require (
	github.com/felixge/httpsnoop v1.0.4
	github.com/google/uuid v1.6.0
)

require (
	github.com/felixge/httpsnoop v1.0.4 // indirect
	github.com/unused/pkg v0.1.0 // indirect; unused
	golang.org/x/sys v0.39.0 // indirect
)
`

	got := annotateGoMod(input, usedMods)
	if got != want {
		gotLines := strings.Split(got, "\n")
		wantLines := strings.Split(want, "\n")
		for i := 0; i < len(gotLines) || i < len(wantLines); i++ {
			g, w := "", ""
			if i < len(gotLines) {
				g = gotLines[i]
			}
			if i < len(wantLines) {
				w = wantLines[i]
			}
			if g != w {
				t.Errorf("line %d:\n got:  %q\n want: %q", i+1, g, w)
			}
		}
	}
}

func TestAnnotateGoModPreservesTrailingNewline(t *testing.T) {
	input := "module x\n\nrequire golang.org/x/sys v1.0.0 // indirect\n"
	result := annotateGoMod(input, map[string]bool{})
	if !strings.HasSuffix(result, "\n") {
		t.Error("trailing newline lost")
	}
	if strings.HasSuffix(result, "\n\n") {
		t.Error("extra trailing newline added")
	}
}

func TestParseGoMod(t *testing.T) {
	input := `module example.com/myapp

go 1.22.0

require github.com/single/dep v1.0.0

require (
	github.com/foo/bar v1.2.3
	github.com/baz/qux v0.1.0 // indirect
	github.com/orig/mod v1.0.0 // indirect
)

replace (
	github.com/baz/qux => ../local/baz
	github.com/orig/mod => github.com/replacement/mod v2.3.4
)
`
	module := GoVars{}.parseGoMod(input, "tmp/myapp/")
	if module.name != "example.com/myapp" {
		t.Errorf("modulePath = %q, want %q", module.name, "example.com/myapp")
	}
	wantRequires := map[string]string{
		"github.com/single/dep": "v1.0.0",
		"github.com/foo/bar":    "v1.2.3",
		"github.com/baz/qux":    "v0.1.0",
		"github.com/orig/mod":   "v1.0.0",
	}
	for k, v := range wantRequires {
		if module.requires[k] != v {
			t.Errorf("requires[%q] = %q, want %q", k, module.requires[k], v)
		}
	}
	localRT := module.replaces["github.com/baz/qux"]
	if localRT.localPath != "../local/baz" {
		t.Errorf("replaces[baz/qux].localPath = %q, want %q", localRT.localPath, "../local/baz")
	}
	modRT := module.replaces["github.com/orig/mod"]
	if modRT.modPath != "github.com/replacement/mod" || modRT.version != "v2.3.4" {
		t.Errorf("replaces[orig/mod] = {%q %q}, want {replacement/mod v2.3.4}", modRT.modPath, modRT.version)
	}
}

func TestFindModuleForImport(t *testing.T) {
	mods := map[string]string{
		"github.com/foo/bar":       "dummy",
		"github.com/foo/bar/extra": "dummy",
		"golang.org/x/sys":         "dummy",
	}
	cases := []struct{ imp, want string }{
		{"github.com/foo/bar/pkg", "github.com/foo/bar"},
		{"github.com/foo/bar/extra/thing", "github.com/foo/bar/extra"},
		{"golang.org/x/sys", "golang.org/x/sys"},
		{"fmt", "std"},
		{"github.com/other/pkg", ""},
	}
	module := Module{requires: mods}
	for _, tc := range cases {
		got, _ := module.findModuleForImport(tc.imp)
		if got != tc.want {
			t.Errorf("findModuleForImport(%q) = %q, want %q", tc.imp, got, tc.want)
		}
	}
}

// TestFindUsedModulesTransitive verifies that a module pulled in transitively
// through a direct dep's imports is marked used.
func TestFindUsedModulesTransitive(t *testing.T) {
	tmp := t.TempDir()

	// engine is a local-replace dep that imports DataDog/zstd.
	engineDir := filepath.Join(tmp, "engine")
	if err := os.MkdirAll(engineDir, 0755); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(engineDir, "engine.go"), []byte(
		"package engine\nimport _ \"github.com/DataDog/zstd\"\n"), 0644))

	module := Module{
		dir:  tmp,
		name: "example.com/app",
		requires: map[string]string{
			"engine":                  "v0.0.0",
			"github.com/DataDog/zstd": "v1.5.5",
			"github.com/unused/pkg":   "v0.1.0",
		},
		replaces: map[string]Replacement{"engine": {localPath: engineDir}},
		GO:       findGoDirs(),
	}
	pkgs := map[string]Package{
		"example.com/app/cmd/main": {isMain: true, imports: []string{"engine"}},
	}

	used := module.findUsedModules(pkgs, makeTagChecker(nil))

	if !used["engine"] {
		t.Error("engine should be used")
	}
	if !used["github.com/DataDog/zstd"] {
		t.Error("DataDog/zstd should be used (transitive via engine)")
	}
	if used["github.com/unused/pkg"] {
		t.Error("unused/pkg should not be used")
	}
}

func TestFileIncluded(t *testing.T) {
	noExtra := makeTagChecker(knownTags)
	tags := maps.Clone(knownTags)
	tags["mint"] = true
	withMint := makeTagChecker(tags)

	cases := []struct {
		src   string
		tagOK func(string) bool
		want  bool
	}{
		{"package foo\n", noExtra, true},
		{"//go:build linux\npackage foo\n", noExtra, true},
		{"//go:build windows || darwin\npackage foo\n", noExtra, true},
		{"//go:build go1.18\npackage foo\n", noExtra, true},
		{"//go:build mint\npackage foo\n", noExtra, false},
		{"//go:build ignore\npackage foo\n", noExtra, false},
		{"//go:build mint && linux\npackage foo\n", noExtra, false},
		{"// Copyright notice\n\n//go:build mint\n\npackage foo\n", noExtra, false},
		// With mint allowed via go-mod-annotate:tags directive:
		{"//go:build mint\npackage foo\n", withMint, true},
		{"//go:build mint && linux\npackage foo\n", withMint, true},
		{"//go:build ignore\npackage foo\n", withMint, false},
	}
	for _, tc := range cases {
		got := fileIncluded([]byte(tc.src), tc.tagOK)
		if got != tc.want {
			t.Errorf("fileIncluded(%q) = %v, want %v", tc.src, got, tc.want)
		}
	}
}

func TestParseGoModAllowedTags(t *testing.T) {
	input := `module example.com/myapp

// go-mod-annotate:tags pro integration

go 1.22.0

require (
	github.com/foo/bar v1.2.3
)
`
	module := GoVars{}.parseGoMod(input, "/tmp/myapp")
	if !module.allowedTags["pro"] {
		t.Error("expected 'pro' in allowedTags")
	}
	if !module.allowedTags["integration"] {
		t.Error("expected 'integration' in allowedTags")
	}
	if module.allowedTags["mint"] {
		t.Error("'mint' should not be in allowedTags")
	}
}

// TestFindUsedModulesIgnoresCustomTagFiles verifies that files gated on custom
// build tags (like //go:build mint) are not followed for imports.
func TestFindUsedModulesIgnoresCustomTagFiles(t *testing.T) {
	tmp := t.TempDir()
	minioDir := filepath.Join(tmp, "minio")
	if err := os.MkdirAll(minioDir, 0755); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(minioDir, "minio.go"), []byte(
		"package minio\nimport _ \"fmt\"\n"), 0644))
	// functional_tests.go has a custom build tag — should be ignored.
	must(t, os.WriteFile(filepath.Join(minioDir, "functional_tests.go"), []byte(
		"//go:build mint\npackage minio\nimport _ \"github.com/dustin/go-humanize\"\n"), 0644))

	module := Module{
		dir:  tmp,
		name: "example.com/app",
		requires: map[string]string{
			"minio":                         "v0.0.0",
			"github.com/dustin/go-humanize": "v1.0.0",
		},
		replaces: map[string]Replacement{"minio": {localPath: minioDir}},
		GO:       findGoDirs(),
	}
	pkgs := map[string]Package{
		"example.com/app/cmd/main": {isMain: true, imports: []string{"minio"}},
	}

	used := module.findUsedModules(pkgs, makeTagChecker(nil))

	if !used["minio"] {
		t.Error("minio should be used")
	}
	if used["github.com/dustin/go-humanize"] {
		t.Error("go-humanize should not be used (only in mint-tagged file)")
	}
}

// TestFindUsedModulesIgnoresTestImports verifies that a module only imported
// by test files of a dependency is NOT marked used.
func TestFindUsedModulesIgnoresTestImports(t *testing.T) {
	tmp := t.TempDir()

	minioDir := filepath.Join(tmp, "minio")
	if err := os.MkdirAll(minioDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Regular source file — does not import go-humanize.
	must(t, os.WriteFile(filepath.Join(minioDir, "minio.go"), []byte(
		"package minio\nimport _ \"fmt\"\n"), 0644))
	// Test file — imports go-humanize (must be ignored by our tool).
	must(t, os.WriteFile(filepath.Join(minioDir, "minio_test.go"), []byte(
		"package minio\nimport _ \"github.com/dustin/go-humanize\"\n"), 0644))

	module := Module{
		dir:  tmp,
		name: "example.com/app",
		requires: map[string]string{
			"minio":                         "v0.0.0",
			"github.com/dustin/go-humanize": "v1.0.0",
		},
		replaces: map[string]Replacement{"minio": {localPath: minioDir}},
		GO:       findGoDirs(),
	}
	pkgs := map[string]Package{
		"example.com/app/cmd/main": {isMain: true, imports: []string{"minio"}},
	}

	used := module.findUsedModules(pkgs, makeTagChecker(nil))

	if !used["minio"] {
		t.Error("minio should be used")
	}
	if used["github.com/dustin/go-humanize"] {
		t.Error("go-humanize should not be used (only in minio test files)")
	}
}

// TestFindPackageDirModuleReplacement verifies that a replace directive pointing
// to another module (not a local path) resolves via the module cache, including
// the !-encoding for uppercase letters in the replacement module path.
func TestFindPackageDirModuleReplacement(t *testing.T) {
	tmp := t.TempDir()

	// github.com/DataDog/zstd encodes to github.com/!data!dog/zstd in the cache.
	wantDir := filepath.Join(tmp, filepath.FromSlash(moduleToCache("github.com/DataDog/zstd")+"@v1.5.5"), "subpkg")
	must(t, os.MkdirAll(wantDir, 0755))

	GO := findGoDirs()
	GO.MODCACHE = tmp

	module := Module{
		dir:      tmp,
		name:     "example.com/app",
		requires: map[string]string{"github.com/orig/zstd": "v0.0.0"},
		replaces: map[string]Replacement{
			"github.com/orig/zstd": {modPath: "github.com/DataDog/zstd", version: "v1.5.5"},
		},
		allowedTags: make(map[string]bool),
		GO:          GO,
	}
	got, err := module.findPackageDir("github.com/orig/zstd/subpkg")
	if err != nil {
		t.Error(err)
	} else if got != wantDir {
		t.Errorf("got %q, want %q", got, wantDir)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
