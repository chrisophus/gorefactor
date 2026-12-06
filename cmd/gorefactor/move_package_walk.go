package main

import (
	"go/ast"
	"go/types"
	"sort"
	"strings"
)

// mpRef is one identifier occurrence that resolves to an object.
type mpRef struct {
	f       *mpFile
	id      *ast.Ident
	sel     *ast.SelectorExpr // set when id is the Sel of a package-qualified selector
	obj     types.Object
	inMoved bool // inside code that is moving
}

// unitAt returns the unit whose range contains the offset, if any.
func (r *mpRun) unitAt(f *mpFile, off int) *mpUnit {
	for _, u := range r.byFile[f] {
		if off >= u.start && off < u.end {
			return u
		}
	}
	return nil
}

// walk calls fn for every identifier of f that resolves to an object. For a
// package-qualified selector `pkg.Name` the Sel identifier is reported with
// the selector attached, and the qualifier itself is reported as a PkgName.
func (r *mpRun) walk(f *mpFile, fn func(mpRef)) {
	info := f.pkg.TypesInfo
	fset := r.w.fset
	ast.Inspect(f.syn, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.SelectorExpr:
			x, ok := n.X.(*ast.Ident)
			if !ok {
				return true
			}
			pn, isPkg := info.Uses[x].(*types.PkgName)
			if !isPkg {
				return true
			}
			in := r.unitAt(f, f.offset(fset, n.Pos())) != nil
			fn(mpRef{f: f, id: x, obj: pn, inMoved: in})
			if obj := info.Uses[n.Sel]; obj != nil {
				fn(mpRef{f: f, id: n.Sel, sel: n, obj: obj, inMoved: in})
			}
			return false
		case *ast.Ident:
			obj := info.Uses[n]
			if obj == nil {
				obj = info.Defs[n]
			}
			if obj != nil {
				fn(mpRef{f: f, id: n, obj: obj, inMoved: r.unitAt(f, f.offset(fset, n.Pos())) != nil})
			}
		}
		return true
	})
}

// pkgAfter is the import path of the package ref lives in once the move is done.
func (r *mpRun) pkgAfter(ref mpRef) string {
	if ref.inMoved {
		return r.dest.path
	}
	return ref.f.pkg.PkgPath
}

// analyze looks at every reference to decide what must be exported and what
// cannot move.
func (r *mpRun) analyze() {
	for _, f := range r.w.files {
		r.walk(f, r.analyzeRef)
	}
	r.checkExports()
	r.checkCollisions()
}

func (r *mpRun) analyzeRef(ref mpRef) {
	if _, isPkg := ref.obj.(*types.PkgName); isPkg {
		return
	}
	key := posKey(r.w.fset, ref.obj.Pos())
	if mv, ok := r.moved[key]; ok {
		r.analyzeMovedRef(ref, key, mv)
		return
	}
	if ref.inMoved {
		r.analyzeStayingRef(ref)
	}
}

func (r *mpRun) analyzeMovedRef(ref mpRef, key string, mv *mpMovedObj) {
	if r.pkgAfter(ref) == r.dest.path || isExportedName(mv.name) {
		return
	}
	if _, done := r.exports[key]; done {
		return
	}
	where := r.w.position(ref.id.Pos())
	label := mv.name
	if mv.owner != "" {
		label = mv.owner + "." + mv.name
	}
	switch {
	case mv.file.isTest():
		r.problem("%s is declared in a test file and used from outside the destination (%s); test-file declarations are not importable", label, where)
		return
	case mv.kind == "ifacemethod":
		r.problem("unexported interface method %s is called from outside the destination (%s); exporting it would change every implementation, do that first", label, where)
		return
	case r.opts.noExport:
		r.problem("%s is unexported and used from outside the destination (%s); --no-export forbids exporting it", label, where)
		return
	}
	up, ok := exportedForm(mv.name)
	if !ok {
		r.problem("%s is used from outside the destination (%s) but has no exported form", label, where)
		return
	}
	if mv.kind == "method" && r.w.ifaceMethods[mv.name] {
		r.problem("method %s must be exported (used at %s) but an interface in the module also declares %s; export the interface method too, then retry", label, where, mv.name)
		return
	}
	r.exports[key] = up
	r.exportOut = append(r.exportOut, mpExport{From: label, To: strings.Replace(label, mv.name, up, 1), Kind: mv.kind})
}

func (r *mpRun) analyzeStayingRef(ref mpRef) {
	obj := ref.obj
	if obj.Pkg() == nil || obj.Pkg().Path() != r.srcPath {
		return
	}
	if !isTopLevel(obj) && !isMember(obj) {
		return
	}
	if r.declaredInMoved(obj) {
		return // a field or method declared inside the moved code itself
	}
	if _, kept := r.kept[posKey(r.w.fset, obj.Pos())]; kept {
		r.problem("moved code calls %s, which --keep-method leaves in %s (used at %s); keep the caller behind too, or move the method",
			obj.Name(), r.srcPath, r.w.position(ref.id.Pos()))
		return
	}
	r.noteDep(ref)
	if isExportedName(obj.Name()) {
		return
	}
	r.problem("moved code uses unexported %s, declared at %s, which stays in %s (used at %s); move it too or make the dependency exported first",
		obj.Name(), r.w.position(obj.Pos()), r.srcPath, r.w.position(ref.id.Pos()))
}

// declaredInMoved reports whether obj is declared inside code that is moving
// (an anonymous struct field, a local struct's field, an inline interface method).
func (r *mpRun) declaredInMoved(obj types.Object) bool {
	p := r.w.fset.Position(obj.Pos())
	for _, f := range r.w.files {
		if f.path == p.Filename {
			return r.unitAt(f, p.Offset) != nil
		}
	}
	return false
}

// checkExports refuses exports whose new name is already taken.
func (r *mpRun) checkExports() {
	for key, up := range r.exports {
		mv := r.moved[key]
		if mv.kind == "top" {
			continue // top-level collisions are checked against the destination
		}
		if r.members[mv.owner][up] {
			r.problem("exporting %s.%s as %s collides with an existing member of %s", mv.owner, mv.name, up, mv.owner)
		}
	}
	sort.Slice(r.exportOut, func(i, j int) bool { return r.exportOut[i].From < r.exportOut[j].From })
}

// collectInterfaceMethodNames records every interface method name in the module.
func (w *mpWorld) collectInterfaceMethodNames() {
	w.ifaceMethods = map[string]bool{}
	for _, f := range w.files {
		ast.Inspect(f.syn, func(n ast.Node) bool {
			if it, ok := n.(*ast.InterfaceType); ok {
				for _, m := range it.Methods.List {
					for _, id := range m.Names {
						w.ifaceMethods[id.Name] = true
					}
				}
			}
			return true
		})
	}
}
