//core logic

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/exp/apidiff"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/tools/go/packages"
)

// stableDirective marks a package whose API and JSON encoding are checked.
// It goes in the comment block directly above the package clause.
const stableDirective = "//apicompat:stable"

func main() {
	log.SetFlags(0)
	log.SetPrefix("apicompat: ")
	wd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	success, err := runCheck(context.Background(), os.Stdout, wd, os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	if !success {
		os.Exit(1)
	}
}

type moduleInfo struct {
	modRoot         string
	goModPath       string
	modPath         string
	version         string
	versionInferred bool

	goModData []byte        // content of go.mod
	goModFile *modfile.File // parsed go.mod file

	// pkgPaths maps each importable package, by its path relative to modPath
	// ("" for the module root), to whether it is marked stableDirective.
	pkgPaths map[string]bool

	diagnostics []string            // problems not related to loading specific packages
	pkgs        []*packages.Package // loaded packages with type information

}

type report struct {
	base    moduleInfo
	release moduleInfo

	packages                []packageReport
	haveCompatibleChanges   bool
	haveIncompatibleChanges bool
	haveBaseErrors          bool
	haveReleaseErrors       bool
}

func runCheck(ctx context.Context, w io.Writer, dir string, args []string) (success bool, err error) {

	fs := flag.NewFlagSet("apicompat", flag.ContinueOnError)

	var baseVersion string
	fs.StringVar(&baseVersion, "base", "", "previous version to compare with")

	if err := fs.Parse(args); err != nil {
		return false, err
	}
	if fs.NArg() > 0 {
		return false, fmt.Errorf("usage: apicompat [-base=version]: no arguments allowed")
	}
	if baseVersion != "" && baseVersion != module.CanonicalVersion(baseVersion) {
		return false, fmt.Errorf("-base %q must be a canonical version like v1.2.3", baseVersion)
	}

	modRoot, err := findModuleRoot(dir)
	if err != nil {
		return false, err
	}

	release, err := prepareLocalModule(modRoot)
	if err != nil {
		return false, err
	}

	base, err := prepareDownloadedModule(ctx, release.modPath, baseVersion)
	if err != nil {
		return false, err
	}

	// Check a package if it is marked on either side: removing the marker
	// is itself a break, so the base's markers count too.
	check := make(map[string]bool)
	for _, m := range []moduleInfo{base, release} {
		for rel, stable := range m.pkgPaths {
			if stable {
				check[rel] = true
			}
		}
	}
	if len(check) == 0 {
		fmt.Fprintf(w, "no packages marked %s; nothing to check\n", stableDirective)
		return true, nil
	}
	if err := loadModulePackages(ctx, &release, check); err != nil {
		return false, err
	}
	if err := loadModulePackages(ctx, &base, check); err != nil {
		return false, err
	}

	report, err := makeReleaseReport(ctx, base, release)
	if err != nil {
		return false, err
	}

	fmt.Fprint(w, report.String())
	return report.isSuccessful(), nil
}

func findModuleRoot(dir string) (string, error) {
	d := filepath.Clean(dir)
	for {
		if fi, err := os.Stat(filepath.Join(d, "go.mod")); err == nil && !fi.IsDir() {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return "", fmt.Errorf("%s: cannot find go.mod file", dir)
}

// prepareLocalModule reads the module in the working tree at modRoot and
// collects its packages. Packages are type-checked later by loadModulePackages.
func prepareLocalModule(modRoot string) (m moduleInfo, err error) {

	m = moduleInfo{
		modRoot:   modRoot,
		goModPath: filepath.Join(modRoot, "go.mod"),
	}

	m.goModData, err = os.ReadFile(m.goModPath)
	if err != nil {
		return moduleInfo{}, err
	}
	m.goModFile, err = modfile.ParseLax(m.goModPath, m.goModData, nil)
	if err != nil {
		return moduleInfo{}, err
	}
	if m.goModFile.Module == nil {
		return moduleInfo{}, fmt.Errorf("%s: module directive is missing", m.goModPath)
	}
	m.modPath = m.goModFile.Module.Mod.Path
	if err := module.CheckPath(m.modPath); err != nil {
		return moduleInfo{}, err
	}

	if m.goModFile.Go == nil {
		m.diagnostics = append(m.diagnostics, "go.mod: go directive is missing")
	}

	if m.pkgPaths, err = collectImportPaths(m.modRoot); err != nil {
		return moduleInfo{}, err
	}
	return m, nil
}

func cleanCmdError(err error) error {
	if xerr, ok := err.(*exec.ExitError); ok {
		if stderr := strings.TrimSpace(string(xerr.Stderr)); stderr != "" {
			return errors.New(stderr)
		}
	}
	return err
}

// collectImportPaths walks the module rooted at root and returns every
// importable package, keyed by its slash-separated path relative to root,
// mapped to whether it is marked stableDirective. Packages are found for the
// host's GOOS and GOARCH, so a marker in a file with build constraints may
// be missed.
func collectImportPaths(root string) (map[string]bool, error) {
	pkgPaths := make(map[string]bool)
	err := filepath.Walk(root, func(walkPath string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Avoid .foo, _foo, and testdata subdirectory trees.
		if !fi.IsDir() {
			return nil
		}
		if walkPath != root {
			base := filepath.Base(walkPath)
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || base == "testdata" || base == "internal" || base == "vendor" {
				return filepath.SkipDir
			}
			// A nested module is not part of this module.
			if _, err := os.Stat(filepath.Join(walkPath, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}

		p, err := build.Default.ImportDir(walkPath, 0)
		if err != nil {
			if nogoErr := (*build.NoGoError)(nil); errors.As(err, &nogoErr) {
				// No .go files found in directory. That's ok, we'll keep
				// searching.
				return nil
			}
			return err
		}

		rel, err := filepath.Rel(root, p.Dir)
		if err != nil {
			return err
		}
		if rel == "." {
			rel = "" // the module root, as trimPathPrefix names it
		}
		stable, err := hasStableDirective(p.Dir, p.GoFiles)
		if err != nil {
			return err
		}
		pkgPaths[filepath.ToSlash(rel)] = stable
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing packages in %s: %v", root, err)
	}
	return pkgPaths, nil
}

// hasStableDirective reports whether any of files in dir has stableDirective
// in the comment block directly above its package clause. Only the package
// clause is parsed, so this is cheap.
func hasStableDirective(dir string, files []string) (bool, error) {
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return false, err
		}
		if f.Doc == nil {
			continue
		}
		for _, c := range f.Doc.List {
			if c.Text == stableDirective {
				return true, nil
			}
		}
	}
	return false, nil
}

// loadModulePackages type-checks the packages of m whose relative paths are
// in check, and stores them in m.pkgs.
func loadModulePackages(ctx context.Context, m *moduleInfo, check map[string]bool) (err error) {
	var pkgPaths []string
	for rel := range check {
		if _, ok := m.pkgPaths[rel]; ok {
			pkgPaths = append(pkgPaths, path.Join(m.modPath, rel))
		}
	}
	m.pkgs, err = loadPackages(ctx, m.modRoot, pkgPaths)
	return err
}

// loadPackages type-checks pkgPaths with modRoot as the main module and
// returns them sorted by package path. Package errors are reported in each
// package's Errors field; err is set only if loading failed as a whole.
func loadPackages(ctx context.Context, modRoot string, pkgPaths []string) (pkgs []*packages.Package, err error) {
	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedTypes | packages.NeedImports | packages.NeedDeps,
		Dir:     modRoot,
		Context: ctx,
	}
	if len(pkgPaths) > 0 {
		pkgs, err = packages.Load(cfg, pkgPaths...)
		if err != nil {
			return nil, err
		}
	}

	// Sort the returned packages by path.
	// packages.Load makes no guarantee about the order of returned packages.
	sort.Slice(pkgs, func(i, j int) bool {
		return pkgs[i].PkgPath < pkgs[j].PkgPath
	})

	// Trim modRoot from file paths in errors.
	prefix := modRoot + string(os.PathSeparator)
	for _, pkg := range pkgs {
		for i := range pkg.Errors {
			pkg.Errors[i].Pos = strings.TrimPrefix(pkg.Errors[i].Pos, prefix)
		}
	}

	return pkgs, nil
}

// prepareDownloadedModule downloads version of modPath (the latest release if
// version is "") and collects its packages. Packages are type-checked later by
// loadModulePackages.
func prepareDownloadedModule(ctx context.Context, modPath, version string) (m moduleInfo, err error) {
	m = moduleInfo{modPath: modPath}
	if err := module.CheckPath(modPath); err != nil {
		return moduleInfo{}, err
	}

	if version == "" {
		// Unspecified version: use the latest release.
		m.versionInferred = true
		if m.version, err = getBaseVersion(ctx, modPath); err != nil {
			return moduleInfo{}, err
		}
	} else {
		_, pathMajor, _ := module.SplitPathVersion(modPath)
		if err := module.CheckPathMajor(version, pathMajor); err != nil {
			return moduleInfo{}, fmt.Errorf("base version %s does not belong to module %s: %w", version, modPath, err)
		}
		m.version = version
	}

	// Download the module into the cache and load the mod file.
	v := module.Version{Path: modPath, Version: m.version}
	if m.modRoot, m.goModPath, err = downloadModule(ctx, v); err != nil {
		return moduleInfo{}, err
	}
	if m.goModData, err = os.ReadFile(m.goModPath); err != nil {
		return moduleInfo{}, err
	}
	if m.goModFile, err = modfile.ParseLax(m.goModPath, m.goModData, nil); err != nil {
		return moduleInfo{}, err
	}
	if m.goModFile.Module == nil {
		return moduleInfo{}, fmt.Errorf("%s: missing module directive", m.goModPath)
	}
	m.modPath = m.goModFile.Module.Mod.Path

	// Packages are loaded in place from the module cache. The directory is
	// read-only, which is fine: a tidy go.mod and go.sum need no writes.
	if m.pkgPaths, err = collectImportPaths(m.modRoot); err != nil {
		return moduleInfo{}, err
	}
	return m, nil
}

func getBaseVersion(ctx context.Context, modPath string) (baseVersion string, err error) {
	// use @latest
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Version}}", modPath+"@latest")
	cmd.Dir = os.TempDir() // run outside the repo so a local go.mod doesn't affect the query

	out, err := cmd.Output()
	if err != nil {
		var xerr *exec.ExitError
		if errors.As(err, &xerr) && strings.Contains(string(xerr.Stderr), "no matching versions") {
			return "", fmt.Errorf("no released version of %s found; pass -base=vX.Y.Z", modPath)
		}
		return "", cleanCmdError(err)
	}
	return strings.TrimSpace(string(out)), nil
}

// downloadModule downloads a specific version of a module to the
// module cache using 'go mod download'.
func downloadModule(ctx context.Context, m module.Version) (modRoot, goModPath string, err error) {

	tmpDir, err := os.MkdirTemp("", "apicompat-download")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(tmpDir)
	cmd := exec.CommandContext(ctx, "go", "mod", "download", "-json", "--", m.Path+"@"+m.Version)
	cmd.Dir = tmpDir
	out, err := cmd.Output()
	var xerr *exec.ExitError
	if err != nil {
		var ok bool
		if xerr, ok = err.(*exec.ExitError); !ok {
			return "", "", err
		}
	}

	// If 'go mod download' exited unsuccessfully but printed well-formed JSON
	// with an error, return that error.
	parsed := struct{ Dir, GoMod, Error string }{}
	if jsonErr := json.Unmarshal(out, &parsed); jsonErr != nil {
		if xerr != nil {
			return "", "", cleanCmdError(xerr)
		}
		return "", "", jsonErr
	}
	if parsed.Error != "" {
		return "", "", errors.New(parsed.Error)
	}
	if xerr != nil {
		return "", "", cleanCmdError(xerr)
	}
	return parsed.Dir, parsed.GoMod, nil
}

func makeReleaseReport(ctx context.Context, base, release moduleInfo) (report, error) {

	isInternal := func(modPath, pkgPath string) bool {

		for pkgPath != modPath && pkgPath != "." {
			if path.Base(pkgPath) == "internal" {
				return true
			}
			pkgPath = path.Dir(pkgPath)
		}
		return false
	}
	r := report{
		base:    base,
		release: release,
	}
	for _, pair := range zipPackages(base.modPath, base.pkgs, release.modPath, release.pkgs) {
		basePkg, releasePkg := pair.base, pair.release
		switch {
		case releasePkg == nil:
			// Package removed
			if internal := isInternal(base.modPath, basePkg.PkgPath); !internal || len(basePkg.Errors) > 0 {
				pr := packageReport{
					path:       basePkg.PkgPath,
					baseErrors: basePkg.Errors,
				}
				if !internal {
					pr.Report = apidiff.Report{
						Changes: []apidiff.Change{{
							Message:    "package removed",
							Compatible: false,
						}},
					}
				}
				r.addPackage(pr)
			}

		case basePkg == nil:
			// Package added
			if internal := isInternal(release.modPath, releasePkg.PkgPath); !internal || len(releasePkg.Errors) > 0 {
				pr := packageReport{
					path:          releasePkg.PkgPath,
					releaseErrors: releasePkg.Errors,
				}
				if !internal {
					pr.Report = apidiff.Report{
						Changes: []apidiff.Change{{
							Message:    "package added",
							Compatible: true,
						}},
					}
				}
				r.addPackage(pr)
			}

		default:
			// Matched packages
			// Both packages are internal or neither; we only consider path components
			// after the module path.
			internal := isInternal(release.modPath, releasePkg.PkgPath)
			if !internal && basePkg.Name != "main" && releasePkg.Name != "main" {
				var changes []apidiff.Change
				rel, _ := trimPathPrefix(basePkg.PkgPath, base.modPath)
				if base.pkgPaths[rel] && !release.pkgPaths[rel] {
					changes = append(changes, apidiff.Change{Message: "package no longer marked " + stableDirective})
				}
				changes = append(changes, apidiff.Changes(basePkg.Types, releasePkg.Types).Changes...)
				pr := packageReport{
					path:          basePkg.PkgPath,
					baseErrors:    basePkg.Errors,
					releaseErrors: releasePkg.Errors,
					Report:        apidiff.Report{Changes: changes},
				}
				r.addPackage(pr)
			}
		}
	}

	return r, nil
}

type packageReport struct {
	apidiff.Report
	path                      string
	baseErrors, releaseErrors []packages.Error
}

type packagePair struct {
	base, release *packages.Package
}

func zipPackages(baseModPath string, basePkgs []*packages.Package, releaseModPath string, releasePkgs []*packages.Package) []packagePair {
	baseIndex, releaseIndex := 0, 0
	var pairs []packagePair
	for baseIndex < len(basePkgs) || releaseIndex < len(releasePkgs) {
		var basePkg, releasePkg *packages.Package
		var baseSuffix, releaseSuffix string
		if baseIndex < len(basePkgs) {
			basePkg = basePkgs[baseIndex]
			baseSuffix, _ = trimPathPrefix(basePkg.PkgPath, baseModPath)
		}
		if releaseIndex < len(releasePkgs) {
			releasePkg = releasePkgs[releaseIndex]
			releaseSuffix, _ = trimPathPrefix(releasePkg.PkgPath, releaseModPath)
		}

		var pair packagePair
		if basePkg != nil && (releasePkg == nil || baseSuffix < releaseSuffix) {
			// Package removed
			pair = packagePair{basePkg, nil}
			baseIndex++
		} else if releasePkg != nil && (basePkg == nil || releaseSuffix < baseSuffix) {
			// Package added
			pair = packagePair{nil, releasePkg}
			releaseIndex++
		} else {
			// Matched packages.
			pair = packagePair{basePkg, releasePkg}
			baseIndex++
			releaseIndex++
		}
		pairs = append(pairs, pair)
	}
	return pairs
}

// trimPathPrefix returns p without prefix, matching only on path-element
// boundaries. It reports whether p is under prefix; if not, it returns p unchanged.
func trimPathPrefix(p, prefix string) (string, bool) {
	if prefix == "" {
		return p, true
	}
	if p == prefix {
		return "", true
	}
	if rest, ok := strings.CutPrefix(p, prefix+"/"); ok {
		return rest, true
	}
	return p, false
}

func (r *report) addPackage(p packageReport) {
	r.packages = append(r.packages, p)
	if len(p.baseErrors) == 0 && len(p.releaseErrors) == 0 {
		// Only count compatible and incompatible changes if there were no errors.
		// When there are errors, definitions may be missing, and fixes may appear
		// incompatible when they are not. Changes will still be reported, but
		// they won't affect the exit status.
		for _, c := range p.Changes {
			if !c.Compatible && len(p.releaseErrors) == 0 {
				r.haveIncompatibleChanges = true
			} else if c.Compatible && len(p.baseErrors) == 0 && len(p.releaseErrors) == 0 {
				r.haveCompatibleChanges = true
			}
		}
	}
	if len(p.baseErrors) > 0 {
		r.haveBaseErrors = true
	}
	if len(p.releaseErrors) > 0 {
		r.haveReleaseErrors = true
	}
}

func (r *report) isSuccessful() bool {
	return !r.haveIncompatibleChanges && !r.haveReleaseErrors
}

// String returns a human-readable report that lists errors, compatible changes,
// and incompatible changes in each package, followed by a summary.
func (r *report) String() string {
	buf := &strings.Builder{}
	for _, p := range r.packages {
		buf.WriteString(p.String())
	}

	if len(r.release.diagnostics) > 0 {
		buf.WriteString("# diagnostics\n")
		for _, d := range r.release.diagnostics {
			fmt.Fprintln(buf, d)
		}
		buf.WriteByte('\n')
	}

	buf.WriteString("# summary\n")
	baseVersion := r.base.version
	if r.base.modPath != r.release.modPath {
		baseVersion = r.base.modPath + "@" + baseVersion
	}
	if r.base.versionInferred {
		fmt.Fprintf(buf, "Inferred base version: %s\n", baseVersion)
	} else {
		fmt.Fprintf(buf, "Base version: %s\n", baseVersion)
	}

	if r.haveBaseErrors {
		fmt.Fprintln(buf, "Errors were found in the base version. Some API changes may be omitted.")
	}

	switch {
	case r.haveReleaseErrors:
		fmt.Fprintln(buf, "Errors were found in the local version.")
	case r.haveIncompatibleChanges:
		fmt.Fprintln(buf, "Incompatible changes were found.")
	default:
		fmt.Fprintln(buf, "No incompatible changes.")
	}

	return buf.String()
}

func (p *packageReport) String() string {
	if len(p.Changes) == 0 && len(p.baseErrors) == 0 && len(p.releaseErrors) == 0 {
		return ""
	}
	buf := &strings.Builder{}
	fmt.Fprintf(buf, "# %s\n", p.path)
	if len(p.baseErrors) > 0 {
		fmt.Fprintf(buf, "## errors in base version:\n")
		for _, e := range p.baseErrors {
			fmt.Fprintln(buf, e)
		}
		buf.WriteByte('\n')
	}
	if len(p.releaseErrors) > 0 {
		fmt.Fprintf(buf, "## errors in local version:\n")
		for _, e := range p.releaseErrors {
			fmt.Fprintln(buf, e)
		}
		buf.WriteByte('\n')
	}
	if len(p.Changes) > 0 {
		var compatible, incompatible []apidiff.Change
		for _, c := range p.Changes {
			if c.Compatible {
				compatible = append(compatible, c)
			} else {
				incompatible = append(incompatible, c)
			}
		}
		if len(incompatible) > 0 {
			fmt.Fprintf(buf, "## incompatible changes\n")
			for _, c := range incompatible {
				fmt.Fprintln(buf, c.Message)
			}
		}
		if len(compatible) > 0 {
			fmt.Fprintf(buf, "## compatible changes\n")
			for _, c := range compatible {
				fmt.Fprintln(buf, c.Message)
			}
		}
		buf.WriteByte('\n')
	}
	return buf.String()
}
