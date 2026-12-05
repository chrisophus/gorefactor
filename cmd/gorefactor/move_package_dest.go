package main

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// mpDest is the destination package: where it lives, its name, and the
// top-level names it already declares.
type mpDest struct {
	path  string // import path
	dir   string // absolute directory
	pkg   string // package name
	names map[string]string
}

// scan records the names already declared in the destination directory and
// fixes its package name (the existing one, --package, or the directory name).
func (d *mpDest) scan(pkgOpt string) error {
	d.names = map[string]string{}
	entries, err := os.ReadDir(d.dir)
	if os.IsNotExist(err) {
		return d.setPackage(pkgOpt, "")
	}
	if err != nil {
		return err
	}
	existing := ""
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		af, perr := goparser.ParseFile(token.NewFileSet(), filepath.Join(d.dir, e.Name()), nil, 0)
		if perr != nil {
			return parseErrorf("destination file %s does not parse: %v", e.Name(), perr)
		}
		if strings.HasSuffix(af.Name.Name, "_test") {
			continue
		}
		existing = af.Name.Name
		d.noteDecls(af, e.Name())
	}
	return d.setPackage(pkgOpt, existing)
}

func (d *mpDest) noteDecls(af *ast.File, file string) {
	for _, decl := range af.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Recv == nil {
				d.names[decl.Name.Name] = file
			}
		case *ast.GenDecl:
			for _, s := range decl.Specs {
				for _, id := range mpSpecNames(s) {
					d.names[id.Name] = file
				}
			}
		}
	}
}

func (d *mpDest) setPackage(opt, existing string) error {
	name := opt
	if name == "" {
		name = existing
	}
	if name == "" {
		name = filepath.Base(d.dir)
	}
	if existing != "" && name != existing {
		return usageErrorf("destination %s already holds package %s, not %s", d.dir, existing, name)
	}
	if !token.IsIdentifier(name) {
		return usageErrorf("%q is not a package name; pass --package", name)
	}
	d.pkg = name
	return nil
}

// checkCollisions refuses names that already exist in the destination.
func (r *mpRun) checkCollisions() {
	for key, m := range r.moved {
		if m.kind != "top" {
			continue
		}
		name := m.name
		if n, ok := r.exports[key]; ok {
			name = n
		}
		if file, clash := r.dest.names[name]; clash {
			r.problem("name collision: %s already exists in the destination (%s)", name, file)
		}
	}
}
