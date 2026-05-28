package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Replacement struct {
	localPath string // non-empty for local-path replaces
	modPath   string // non-empty for module-replacement replaces
	version   string // version for module-replacement replaces
}

type Module struct {
	dir         string                 // filesystem path
	name        string                 // import name
	requires    map[string]string      // module path → version
	replaces    map[string]Replacement // module path → replacement
	allowedTags map[string]bool        // extra tags from "// go-mod-annotate:tags" directive
	content     string
	GO          GoVars
}

type Package struct {
	isMain  bool
	imports []string
}

func (GO GoVars) readGoMod(path string) Module {
	content, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", path, err)
		os.Exit(1)
	}
	return GO.parseGoMod(string(content), filepath.Dir(path))
}

func (GO GoVars) parseGoMod(content, dir string) Module {

	module := Module{
		dir:         dir,
		requires:    make(map[string]string),
		replaces:    make(map[string]Replacement),
		allowedTags: maps.Clone(knownTags),
		content:     content,
		GO:          GO,
	}
	scanner := bufio.NewScanner(strings.NewReader(module.content))
	var block string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		// Directive comment: // go-mod-annotate:tags tag1 tag2 ...
		if strings.HasPrefix(line, "// go-mod-annotate:tags") {
			rest := strings.TrimSpace(line[len("// go-mod-annotate:tags"):])
			for _, tag := range strings.FieldsFunc(rest, func(r rune) bool {
				return r == ',' || r == ' ' || r == '\t'
			}) {
				if len(tag) > 1 && tag[0] == '!' {
					module.allowedTags[tag[1:]] = false
				} else {
					module.allowedTags[tag] = true
				}
			}
			continue
		}
		if strings.HasPrefix(line, "//") {
			continue
		}
		if line == ")" {
			block = ""
			continue
		}
		switch {
		case strings.HasPrefix(line, "module "):
			module.name = strings.TrimSpace(strings.TrimPrefix(line, "module "))
		case line == "require (":
			block = "require"
		case line == "replace (":
			block = "replace"
		case strings.HasPrefix(line, "require "):
			addRequire(strings.TrimPrefix(line, "require "), module.requires)
		case strings.HasPrefix(line, "replace "):
			addReplace(strings.TrimPrefix(line, "replace "), module.replaces)
		case block == "require":
			addRequire(line, module.requires)
		case block == "replace":
			addReplace(line, module.replaces)
		}
	}
	return module
}

func addRequire(s string, requires map[string]string) {
	fields := strings.Fields(s)
	if len(fields) >= 2 {
		requires[fields[0]] = fields[1]
	}
}

func addReplace(s string, replaces map[string]Replacement) {
	// "from [v] => to [v]"
	parts := strings.SplitN(s, "=>", 2)
	if len(parts) != 2 {
		return
	}
	fromFields := strings.Fields(parts[0])
	toFields := strings.Fields(parts[1])
	if len(fromFields) == 0 || len(toFields) == 0 {
		return
	}
	to := toFields[0]
	if strings.HasPrefix(to, ".") || filepath.IsAbs(to) {
		replaces[fromFields[0]] = Replacement{localPath: to}
	} else {
		ver := ""
		if len(toFields) >= 2 {
			ver = toFields[1]
		}
		replaces[fromFields[0]] = Replacement{modPath: to, version: ver}
	}
}

func (root *Module) findModuleForImport(importPath string) (string, error) {
	best := ""
	for mod := range root.requires {
		if importPath == mod || strings.HasPrefix(importPath, mod+"/") {
			if len(mod) > len(best) {
				best = mod
			}
		}
	}
	if best != "" {
		return best, nil
	}
	if !strings.Contains(importPath, ".") {
		return "std", nil
	}
	return "", fmt.Errorf("module not found: %q", importPath)
}

// moduleToCache converts a module path to its module cache directory encoding:
// each uppercase letter is escaped as !lowercase.
func moduleToCache(modPath string) string {
	var sb strings.Builder
	for _, r := range modPath {
		if r >= 'A' && r <= 'Z' {
			sb.WriteByte('!')
			sb.WriteRune(r + 32)
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

var knownTags = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true,
	"windows": true, "zos": true,
	"386": true, "amd64": true, "arm": true, "arm64": true,
	"loong64": true, "mips": true, "mipsle": true, "mips64": true,
	"mips64le": true, "ppc64": true, "ppc64le": true, "riscv64": true,
	"s390x": true, "sparc64": true, "wasm": true,
	"cgo": true, "gc": true, "gccgo": true, "unix": true, "race": true,

	"ignore": false,
}

func makeTagChecker(known map[string]bool) func(string) bool {
	return func(tag string) bool {
		if v, ok := known[tag]; ok {
			return v
		}
		return strings.HasPrefix(tag, "go1.")
	}
}

// fileIncluded returns false if the file's build constraints require
// disallowed tag, meaning the file is excluded from normal builds.
func fileIncluded(content []byte, tagOK func(string) bool) bool {
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !strings.HasPrefix(line, "//") {
			continue
		}
		if !constraint.IsGoBuild(line) && !constraint.IsPlusBuild(line) {
			continue
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			log.Fatalf("bad constraint %q: %v", line, err)
		}
		if !expr.Eval(tagOK) {
			return false
		}
	}
	return true
}

type GoVars struct {
	ROOT     string
	MODCACHE string
}

func findGoDirs() GoVars {
	out, err := exec.Command("go", "env", "GOROOT", "GOMODCACHE").Output()
	if err != nil {
		log.Fatalf("Failed to get go env: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		log.Fatalf("bad output from go env: %q", out)
	}
	return GoVars{lines[0], lines[1]}
}

// findPackageDir returns the directory containing source for importPath,
// checking replace directives, vendor/, and the module cache in order.
func (root Module) findPackageDir(importPath string) (string, error) {
	mod, err := root.findModuleForImport(importPath)
	if err != nil {
		return "", err
	}
	rel := filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(importPath, mod), "/"))

	if mod == "std" {
		stdDir := filepath.Join(root.GO.ROOT, "src", importPath)
		if fi, err := os.Stat(stdDir); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("package %q not found at %q", importPath, stdDir)
		}
		return stdDir, nil
	}

	// Replace directive takes priority.
	if replacement, ok := root.replaces[mod]; ok {
		if replacement.localPath != "" {
			if filepath.IsAbs(replacement.localPath) {
				return filepath.Join(replacement.localPath, rel), nil
			} else {
				return filepath.Join(root.dir, replacement.localPath, rel), nil
			}
		}
		// Module replacement: find in cache under the replacement module@version.
		if replacement.modPath != "" && replacement.version != "" {
			pkgDir := filepath.Join(root.GO.MODCACHE, moduleToCache(replacement.modPath)+"@"+replacement.version, rel)
			if fi, err := os.Stat(pkgDir); err != nil || !fi.IsDir() {
				return "", fmt.Errorf("package %q not found at %q", importPath, pkgDir)
			}
			return pkgDir, nil
		}
		panic("empty replace target")
	}

	// Try vendor/.
	vendorDir := filepath.Join(root.dir, "vendor", filepath.FromSlash(importPath))
	if fi, err := os.Stat(vendorDir); err == nil && fi.IsDir() {
		return vendorDir, nil
	}

	// Try module cache.
	version := root.requires[mod]
	if version == "" {
		return "", fmt.Errorf("module %q not in go.mod", mod)
	}
	pkgDir := filepath.Join(root.GO.MODCACHE, moduleToCache(mod)+"@"+version, rel)
	if fi, err := os.Stat(pkgDir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("package %q not found at %q", importPath, pkgDir)
	}
	return pkgDir, nil
}

// parsePackage parses all non-test .go files in a single directory, respecting
// the given build tag checker.
func parsePackage(dir string, tagOK func(string) bool) Package {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Fatal(err)
	}
	var pkg Package
	fileset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			log.Fatal(err)
		}
		if !fileIncluded(content, tagOK) {
			continue
		}
		f, err := parser.ParseFile(fileset, name, content, 0)
		if err != nil {
			log.Fatal(err)
		}
		if f.Name.Name == "main" {
			pkg.isMain = true
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath != "C" {
				pkg.imports = append(pkg.imports, impPath)
			}
		}
	}
	return pkg
}

// parsePackages walks the module root and returns a map of
// importPath -> Package for all non-test packages in the current module.
func (root Module) parsePackages(tagOK func(string) bool) (map[string]Package, error) {
	vendor := filepath.Join(root.dir, "vendor")
	dirs := make(map[string]bool)

	err := filepath.WalkDir(root.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			log.Fatal(err)
		}
		if d.IsDir() && path == vendor {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				dirs[filepath.Dir(path)] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	packages := make(map[string]Package)
	for path := range dirs {
		var importPath string
		if path == root.dir {
			importPath = root.dir
		} else {
			rel, err := filepath.Rel(root.dir, path)
			if err != nil {
				panic(err)
			}
			importPath = root.dir + "/" + strings.ReplaceAll(rel, string(os.PathSeparator), "/")
		}
		packages[importPath] = parsePackage(path, tagOK)
	}

	return packages, nil
}

// findUsedModules returns the set of module paths reachable from any main
// package, following actual package imports through non-test source files.
// External packages are looked up in replace dirs, vendor/, or the module cache.
func (root Module) findUsedModules(packages map[string]Package, tagOK func(string) bool) map[string]bool {
	usedMods := make(map[string]bool)
	visitedPackages := make(map[string]bool)
	parsedDirs := make(map[string]Package)

	var visit func(importPath string)
	visit = func(importPath string) {
		if visitedPackages[importPath] {
			return
		}
		visitedPackages[importPath] = true

		var pkg Package
		if p, ok := packages[importPath]; ok {
			pkg = p
		} else {
			// External package: mark its module used, then recurse into its source.
			mod, err := root.findModuleForImport(importPath)
			if err != nil {
				log.Fatal(err)
			}
			if mod == "std" {
				return
			}
			usedMods[mod] = true
			dir, err := root.findPackageDir(importPath)
			if err != nil {
				log.Fatal(err)
			}
			if p, ok := parsedDirs[dir]; ok {
				pkg = p
			} else {
				pkg = parsePackage(dir, tagOK)
				parsedDirs[dir] = pkg
			}
		}

		for _, imp := range pkg.imports {
			visit(imp)
		}
	}

	for importPath, pkg := range packages {
		if pkg.isMain {
			visit(importPath)
		}
	}
	return usedMods
}

func annotateGoMod(content string, usedMods map[string]bool) string {
	scanner := bufio.NewScanner(strings.NewReader(content))
	var sb strings.Builder
	for scanner.Scan() {
		sb.WriteString(annotateLine(scanner.Text(), usedMods))
		sb.WriteByte('\n')
	}
	return sb.String()
}

func annotateLine(line string, usedMods map[string]bool) string {
	idx := strings.Index(line, "// indirect")
	if idx < 0 {
		return line
	}
	base := line[:idx+len("// indirect")]
	fields := strings.Fields(strings.TrimSpace(line[:idx]))
	if len(fields) == 0 {
		return line
	}
	if !usedMods[fields[0]] {
		return base + "; unused"
	}
	return base
}

func main() {
	modFile := flag.String("f", "go.mod", "path to go.mod file (must be run from module root)")
	flag.Parse()

	GO := findGoDirs()
	module := GO.readGoMod(*modFile)
	if module.name == "" {
		fmt.Fprintln(os.Stderr, "could not determine module path from go.mod")
		os.Exit(1)
	}

	tagOK := makeTagChecker(module.allowedTags)

	packages, err := module.parsePackages(tagOK)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error parsing packages: %v\n", err)
		os.Exit(1)
	}

	hasMain := false
	for _, pkg := range packages {
		if pkg.isMain {
			hasMain = true
			break
		}
	}
	if !hasMain {
		fmt.Fprintln(os.Stderr, "no main packages found in current module")
		os.Exit(1)
	}

	usedMods := module.findUsedModules(packages, tagOK)

	result := annotateGoMod(module.content, usedMods)

	if err := os.WriteFile(*modFile, []byte(result), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "error writing %s: %v\n", *modFile, err)
		os.Exit(1)
	}
}
