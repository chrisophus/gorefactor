package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// mpFile is one source file of the module together with the type information
// of the package variant it was checked in.
type mpFile struct {
	path string // absolute
	pkg  *packages.Package
	syn  *ast.File
	src  []byte
	// external is true for a file of a pkg_test external test package.
	external bool
}

func (f *mpFile) isTest() bool { return strings.HasSuffix(f.path, "_test.go") }

// offset returns the byte offset of pos in this file.
func (f *mpFile) offset(fset *token.FileSet, pos token.Pos) int {
	return fset.File(pos).Offset(pos)
}

// mpWorld is the type-checked module: every file once, in the package variant
// with the most files (the test variant when there is one).
type mpWorld struct {
	fset    *token.FileSet
	modPath string
	modDir  string
	files   []*mpFile
	pkgName map[string]string // import path -> package name
	ignored []string          // files excluded by build constraints
	// ifaceMethods are method names declared by any interface in the module.
	ifaceMethods map[string]bool
}

// posKey identifies an object by where it is declared. Position keys are the
// same for every package variant a file is checked in, unlike object pointers.
func posKey(fset *token.FileSet, pos token.Pos) string {
	p := fset.Position(pos)
	return fmt.Sprintf("%s:%d:%d", p.Filename, p.Line, p.Column)
}

// loadModuleRoot finds the module that contains dir.
func loadModuleRoot(dir string) (path, root string, err error) {
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedModule, Dir: dir}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return "", "", fmt.Errorf("load %s: %w", dir, err)
	}
	if len(pkgs) == 0 || pkgs[0].Module == nil {
		return "", "", usageErrorf("%s is not inside a Go module", dir)
	}
	return pkgs[0].Module.Path, pkgs[0].Module.Dir, nil
}

// loadMoveWorld type-checks the whole module, tests included. The module must
// compile: a move on a broken tree could not tell its own damage from old damage.
func loadMoveWorld(modPath, modDir string) (*mpWorld, error) {
	w := &mpWorld{fset: token.NewFileSet(), modPath: modPath, modDir: modDir, pkgName: map[string]string{}}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedCompiledGoFiles | packages.NeedDeps |
			packages.NeedImports | packages.NeedModule,
		Dir:   modDir,
		Tests: true,
		Fset:  w.fset,
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("load module: %w", err)
	}
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		w.pkgName[strings.TrimSuffix(p.PkgPath, "_test")] = strings.TrimSuffix(p.Name, "_test")
	})
	best := map[string]*packages.Package{}
	for _, p := range pkgs {
		if p.Name == "main" && strings.HasSuffix(p.ID, ".test") {
			continue // generated test main
		}
		w.ignored = append(w.ignored, p.IgnoredFiles...)
		if err := firstPackageError(p); err != nil {
			return nil, err
		}
		for _, syn := range p.Syntax {
			name := w.fset.Position(syn.Pos()).Filename
			if !strings.HasPrefix(name, modDir+string(filepath.Separator)) {
				continue
			}
			if cur, ok := best[name]; !ok || len(p.Syntax) > len(cur.Syntax) {
				best[name] = p
			}
		}
	}
	return w, w.collectFiles(best)
}

func firstPackageError(p *packages.Package) error {
	if len(p.Errors) == 0 {
		return nil
	}
	return fmt.Errorf("package %s does not type-check, fix that first: %w", p.PkgPath, p.Errors[0])
}

func (w *mpWorld) collectFiles(best map[string]*packages.Package) error {
	names := make([]string, 0, len(best))
	for n := range best {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		p := best[name]
		src, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		for _, syn := range p.Syntax {
			if w.fset.Position(syn.Pos()).Filename == name {
				w.files = append(w.files, &mpFile{path: name, pkg: p, syn: syn, src: src,
					external: strings.HasSuffix(p.PkgPath, "_test")})
			}
		}
	}
	return nil
}

// importPathOf returns the import path for a directory inside the module.
func (w *mpWorld) importPathOf(dir string) (string, error) {
	rel, err := filepath.Rel(w.modDir, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", usageErrorf("%s is outside the module at %s", dir, w.modDir)
	}
	if rel == "." {
		return w.modPath, nil
	}
	return w.modPath + "/" + filepath.ToSlash(rel), nil
}

// relPath renders a path relative to the module for messages.
func (w *mpWorld) relPath(p string) string {
	if rel, err := filepath.Rel(w.modDir, p); err == nil {
		return filepath.ToSlash(rel)
	}
	return p
}

func (w *mpWorld) position(pos token.Pos) string {
	p := w.fset.Position(pos)
	return fmt.Sprintf("%s:%d:%d", w.relPath(p.Filename), p.Line, p.Column)
}

// localName returns the name a package is imported by when it has no alias.
func (w *mpWorld) localName(path string) string {
	if n, ok := w.pkgName[path]; ok {
		return n
	}
	return filepath.Base(path)
}

// isTopLevel reports whether obj is declared at package level.
func isTopLevel(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	if _, isPkg := obj.(*types.PkgName); isPkg {
		return false
	}
	return obj.Parent() == obj.Pkg().Scope()
}

// isMember reports whether obj is a struct field or a method.
func isMember(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Var:
		return o.IsField()
	case *types.Func:
		sig, ok := o.Type().(*types.Signature)
		return ok && sig.Recv() != nil
	}
	return false
}
