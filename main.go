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

type replaceTarget struct {
	localPath string // non-empty for local-path replaces
	modPath   string // non-empty for module-replacement replaces
	version   string // version for module-replacement replaces
}

type modInfo struct {
	modulePath  string
	requires    map[string]string        // module path → version
	replaces    map[string]replaceTarget // module path → replacement
	allowedTags map[string]bool          // extra tags from "// go-mod-annotate:tags" directive
}

type pkgInfo struct {
	isMain  bool
	imports []string
}

func parseGoMod(content string) modInfo {
	info := modInfo{
		requires:    make(map[string]string),
		replaces:    make(map[string]replaceTarget),
		allowedTags: maps.Clone(knownTags),
	}
	scanner := bufio.NewScanner(strings.NewReader(content))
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
					info.allowedTags[tag[1:]] = false
				} else {
					info.allowedTags[tag] = true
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
			info.modulePath = strings.TrimSpace(strings.TrimPrefix(line, "module "))
		case line == "require (":
			block = "require"
		case line == "replace (":
			block = "replace"
		case strings.HasPrefix(line, "require "):
			addRequire(strings.TrimPrefix(line, "require "), info.requires)
		case strings.HasPrefix(line, "replace "):
			addReplace(strings.TrimPrefix(line, "replace "), info.replaces)
		case block == "require":
			addRequire(line, info.requires)
		case block == "replace":
			addReplace(line, info.replaces)
		}
	}
	return info
}

func addRequire(s string, requires map[string]string) {
	fields := strings.Fields(s)
	if len(fields) >= 2 {
		requires[fields[0]] = fields[1]
	}
}

func addReplace(s string, replaces map[string]replaceTarget) {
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
		replaces[fromFields[0]] = replaceTarget{localPath: to}
	} else {
		ver := ""
		if len(toFields) >= 2 {
			ver = toFields[1]
		}
		replaces[fromFields[0]] = replaceTarget{modPath: to, version: ver}
	}
}

func requirePaths(info modInfo) []string {
	paths := make([]string, 0, len(info.requires))
	for k := range info.requires {
		paths = append(paths, k)
	}
	return paths
}

func findModuleForImport(importPath string, modulePaths []string) (string, error) {
	best := ""
	for _, mod := range modulePaths {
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

type goVars struct {
	ROOT     string
	MODCACHE string
}

func findGoDirs() goVars {
	out, err := exec.Command("go", "env", "GOROOT", "GOMODCACHE").Output()
	if err != nil {
		log.Fatalf("Failed to get go env: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		log.Fatalf("bad output from go env: %q", out)
	}
	return goVars{lines[0], lines[1]}
}

// findPackageDir returns the directory containing source for importPath,
// checking replace directives, vendor/, and the module cache in order.
func (GO goVars) findPackageDir(importPath string, info modInfo, moduleRoot string, modPaths []string) (string, error) {
	mod, err := findModuleForImport(importPath, modPaths)
	if err != nil {
		return "", err
	}
	rel := filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(importPath, mod), "/"))

	if mod == "std" {
		stdDir := filepath.Join(GO.ROOT, "src", importPath)
		if fi, err := os.Stat(stdDir); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("package %q not found at %q", importPath, stdDir)
		}
		return stdDir, nil
	}

	// Replace directive takes priority.
	if rt, ok := info.replaces[mod]; ok {
		if rt.localPath != "" {
			absLocal := rt.localPath
			if !filepath.IsAbs(rt.localPath) {
				absLocal = filepath.Join(moduleRoot, filepath.FromSlash(rt.localPath))
			}
			return filepath.Join(absLocal, rel), nil
		}
		// Module replacement: find in cache under the replacement module@version.
		if rt.modPath != "" && rt.version != "" {
			pkgDir := filepath.Join(GO.MODCACHE, moduleToCache(rt.modPath)+"@"+rt.version, rel)
			if fi, err := os.Stat(pkgDir); err != nil || !fi.IsDir() {
				return "", fmt.Errorf("package %q not found at %q", importPath, pkgDir)
			}
			return pkgDir, nil
		}
		panic("empty replace target")
	}

	// Try vendor/.
	vendorDir := filepath.Join(moduleRoot, "vendor", filepath.FromSlash(importPath))
	if fi, err := os.Stat(vendorDir); err == nil && fi.IsDir() {
		return vendorDir, nil
	}

	// Try module cache.
	version := info.requires[mod]
	if version == "" {
		return "", fmt.Errorf("module %q not in go.mod", mod)
	}
	pkgDir := filepath.Join(GO.MODCACHE, moduleToCache(mod)+"@"+version, rel)
	if fi, err := os.Stat(pkgDir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("package %q not found at %q", importPath, pkgDir)
	}
	return pkgDir, nil
}

// parseDir parses all non-test .go files in a single directory, respecting
// the given build tag checker.
func parseDir(dir string, tagOK func(string) bool) pkgInfo {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Fatal(err)
	}
	var info pkgInfo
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
			info.isMain = true
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath != "C" {
				info.imports = append(info.imports, impPath)
			}
		}
	}
	return info
}

// parsePackages walks the module root and returns a map of
// importPath -> pkgInfo for all non-test packages in the current module.
func parsePackages(moduleRoot, modulePath string, tagOK func(string) bool) (map[string]pkgInfo, error) {
	packages := make(map[string]pkgInfo)
	fileset := token.NewFileSet()
	err := filepath.WalkDir(moduleRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			log.Fatal(err)
		}
		if d.IsDir() {
			name := d.Name()
			if name == "vendor" || name == "testdata" ||
				strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			log.Fatal(err)
		}
		if !fileIncluded(content, tagOK) {
			return nil
		}
		f, err := parser.ParseFile(fileset, path, content, 0)
		if err != nil {
			log.Fatal(err)
		}
		dir := filepath.Dir(path)
		rel, _ := filepath.Rel(moduleRoot, dir)
		rel = filepath.ToSlash(rel)
		var importPath string
		if rel == "." {
			importPath = modulePath
		} else {
			importPath = modulePath + "/" + rel
		}
		pkg := packages[importPath]
		if f.Name.Name == "main" {
			pkg.isMain = true
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath != "C" {
				pkg.imports = append(pkg.imports, impPath)
			}
		}
		packages[importPath] = pkg
		return nil
	})
	return packages, err
}

// findUsedModules returns the set of module paths reachable from any main
// package, following actual package imports through non-test source files.
// External packages are looked up in replace dirs, vendor/, or the module cache.
func (GO goVars) findUsedModules(packages map[string]pkgInfo, info modInfo, moduleRoot string, tagOK func(string) bool) map[string]bool {
	modPaths := requirePaths(info)
	usedMods := make(map[string]bool)
	visitedPackages := make(map[string]bool)
	parsedDirs := make(map[string]pkgInfo)

	var visit func(importPath string)
	visit = func(importPath string) {
		if visitedPackages[importPath] {
			return
		}
		visitedPackages[importPath] = true

		var pkg pkgInfo
		if p, ok := packages[importPath]; ok {
			pkg = p
		} else {
			// External package: mark its module used, then recurse into its source.
			mod, err := findModuleForImport(importPath, modPaths)
			if err != nil {
				log.Fatal(err)
			}
			if mod == "std" {
				return
			}
			usedMods[mod] = true
			dir, err := GO.findPackageDir(importPath, info, moduleRoot, modPaths)
			if err != nil {
				log.Fatal(err)
			}
			if p, ok := parsedDirs[dir]; ok {
				pkg = p
			} else {
				pkg = parseDir(dir, tagOK)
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

	content, err := os.ReadFile(*modFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", *modFile, err)
		os.Exit(1)
	}

	info := parseGoMod(string(content))
	if info.modulePath == "" {
		fmt.Fprintln(os.Stderr, "could not determine module path from go.mod")
		os.Exit(1)
	}

	tagOK := makeTagChecker(info.allowedTags)

	moduleRoot, err := filepath.Abs(filepath.Dir(*modFile))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error resolving module root: %v\n", err)
		os.Exit(1)
	}

	packages, err := parsePackages(moduleRoot, info.modulePath, tagOK)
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

	GO := findGoDirs()

	usedMods := GO.findUsedModules(packages, info, moduleRoot, tagOK)

	result := annotateGoMod(string(content), usedMods)

	if err := os.WriteFile(*modFile, []byte(result), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "error writing %s: %v\n", *modFile, err)
		os.Exit(1)
	}
}
