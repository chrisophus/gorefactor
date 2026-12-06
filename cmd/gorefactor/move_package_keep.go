package main

import (
	"go/ast"
	"go/token"
	"go/types"
)

// mpKept is a method of a moved type that stays in the source package as a
// function taking the type (--keep-method): a method that belongs to the
// source package's work, not to the type's own job.
type mpKept struct {
	name     string // "Type.Method"
	funcName string
	file     *mpFile
	fd       *ast.FuncDecl
	ptrRecv  bool
}

// keepMethod registers fd as a method to leave behind.
func (r *mpRun) keepMethod(f *mpFile, fd *ast.FuncDecl, name string) {
	if r.kept == nil {
		r.kept = map[string]*mpKept{}
	}
	k := &mpKept{name: name, funcName: r.opts.keep[name], file: f, fd: fd}
	if len(fd.Recv.List) == 1 {
		_, k.ptrRecv = fd.Recv.List[0].Type.(*ast.StarExpr)
	}
	r.kept[posKey(r.w.fset, fd.Name.Pos())] = k
	switch {
	case !token.IsIdentifier(k.funcName):
		r.problem("--keep-method %s: %q is not a function name", name, k.funcName)
	case fd.Recv.List[0].Type != nil && hasTypeParams(fd.Recv.List[0].Type):
		r.problem("--keep-method %s: a method of a generic type cannot be kept as a function", name)
	case f.pkg.Types.Scope().Lookup(k.funcName) != nil:
		r.problem("--keep-method %s: %s already exists in %s; choose another name with %s=<name>", name, k.funcName, r.srcPath, name)
	}
}

func hasTypeParams(recv ast.Expr) bool {
	if s, ok := recv.(*ast.StarExpr); ok {
		recv = s.X
	}
	switch recv.(type) {
	case *ast.IndexExpr, *ast.IndexListExpr:
		return true
	}
	return false
}

// checkKeptNames reports --keep-method values that matched nothing.
func (r *mpRun) checkKeptNames() {
	seen := map[string]bool{}
	for _, k := range r.kept {
		seen[k.name] = true
	}
	for name := range r.opts.keep {
		if !seen[name] {
			r.problem("--keep-method %s: no such method on a type that is moving", name)
		}
	}
}

// keptEdits rewrites, in f, the declarations of kept methods into functions
// and every call of one into a call of the function. It runs before the
// reference edits so that its insertions come first at a shared position.
func (r *mpRun) keptEdits(f *mpFile, fe *mpFileEdit) {
	if len(r.kept) == 0 {
		return
	}
	fset := r.w.fset
	for _, k := range r.kept {
		if k.file == f {
			r.keptDeclEdits(f, fe, k)
		}
	}
	info := f.pkg.TypesInfo
	calls := map[*ast.SelectorExpr]*ast.CallExpr{}
	ast.Inspect(f.syn, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := ast.Unparen(c.Fun).(*ast.SelectorExpr); ok && c.Fun == ast.Expr(sel) {
				calls[sel] = c
			}
		}
		return true
	})
	ast.Inspect(f.syn, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		obj := info.Uses[sel.Sel]
		if obj == nil {
			return true
		}
		if fn, isFn := obj.(*types.Func); isFn {
			obj = fn.Origin()
		}
		k := r.kept[posKey(fset, obj.Pos())]
		if k == nil {
			return true
		}
		r.keptCallEdit(f, fe, k, sel, calls[sel])
		return true
	})
}

// keptDeclEdits turns `func (t *T) m(a A) R` into `func tM(t *T, a A) R`.
func (r *mpRun) keptDeclEdits(f *mpFile, fe *mpFileEdit, k *mpKept) {
	fset := r.w.fset
	fd := k.fd
	open := f.offset(fset, fd.Recv.Opening)
	fe.edits = append(fe.edits, mpEdit{start: open, end: open + 1, text: k.funcName + "("})
	if recv := fd.Recv.List[0]; len(recv.Names) == 0 {
		at := f.offset(fset, recv.Type.Pos())
		fe.edits = append(fe.edits, mpEdit{start: at, end: at, text: "_ "})
	}
	sep := ""
	if fd.Type.Params != nil && len(fd.Type.Params.List) > 0 {
		sep = ", "
	}
	fe.edits = append(fe.edits, mpEdit{start: f.offset(fset, fd.Recv.Closing), end: f.offset(fset, fd.Type.Params.Opening) + 1, text: sep})
}

// keptCallEdit turns `x.m(a)` into `tM(x, a)`, taking the address of x or
// dereferencing it as the method call did implicitly.
func (r *mpRun) keptCallEdit(f *mpFile, fe *mpFileEdit, k *mpKept, sel *ast.SelectorExpr, call *ast.CallExpr) {
	fset := r.w.fset
	where := r.w.position(sel.Sel.Pos())
	info := f.pkg.TypesInfo
	switch {
	case f.external || f.pkg.PkgPath != r.srcPath:
		r.problem("--keep-method %s: it is used outside %s (%s); a kept method becomes an unexported function there", k.name, r.srcPath, where)
		return
	case call == nil:
		r.problem("--keep-method %s: it is used as a value, not called (%s); change that use first", k.name, where)
		return
	case r.unitAt(f, f.offset(fset, sel.Pos())) != nil:
		return // reported by analyzeStayingRef: moved code cannot call what stays
	}
	if s := info.Selections[sel]; s == nil || s.Kind() != types.MethodVal || len(s.Index()) != 1 {
		r.problem("--keep-method %s: it is reached through an embedded field or a method expression (%s); change that use first", k.name, where)
		return
	}
	prefix := k.funcName + "("
	_, xIsPtr := info.TypeOf(sel.X).Underlying().(*types.Pointer)
	switch {
	case k.ptrRecv && !xIsPtr:
		prefix += "&"
	case !k.ptrRecv && xIsPtr:
		if !simpleOperand(sel.X) {
			r.problem("--keep-method %s: cannot rewrite the call at %s (its receiver expression needs a dereference); bind it to a variable first", k.name, where)
			return
		}
		prefix += "*"
	}
	x := f.offset(fset, sel.X.Pos())
	fe.edits = append(fe.edits, mpEdit{start: x, end: x, text: prefix})
	sep := ""
	if len(call.Args) > 0 {
		sep = ", "
	}
	fe.edits = append(fe.edits, mpEdit{start: f.offset(fset, sel.X.End()), end: f.offset(fset, call.Lparen) + 1, text: sep})
	fe.refs++
}

// simpleOperand reports whether `*x` parses as a dereference of all of x.
func simpleOperand(x ast.Expr) bool {
	switch x := x.(type) {
	case *ast.Ident, *ast.ParenExpr, *ast.CallExpr, *ast.IndexExpr:
		return true
	case *ast.SelectorExpr:
		return simpleOperand(x.X)
	}
	return false
}

// keyLiterals gives field names to the struct literals of moved types that
// stay in the source package: inside one package `T{a, b}` is fine, across
// packages go vet reports it (composites).
func (r *mpRun) keyLiterals(f *mpFile, fe *mpFileEdit) {
	if f.external || f.pkg.PkgPath != r.srcPath {
		return
	}
	fset := r.w.fset
	ast.Inspect(f.syn, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		st := r.unkeyedMovedStruct(f, lit)
		if st == nil {
			return true
		}
		for i, e := range lit.Elts {
			fld := st.Field(i)
			at := f.offset(fset, e.Pos())
			fe.edits = append(fe.edits, mpEdit{start: at, end: at, text: r.newNameFor(fld, posKey(fset, fld.Pos())) + ": "})
		}
		fe.keyed++
		return true
	})
}

// unkeyedMovedStruct returns the struct type of lit when lit is a literal
// without field names, in code that stays, of a struct type that moves.
func (r *mpRun) unkeyedMovedStruct(f *mpFile, lit *ast.CompositeLit) *types.Struct {
	if len(lit.Elts) == 0 || r.unitAt(f, f.offset(r.w.fset, lit.Pos())) != nil {
		return nil
	}
	if _, keyed := lit.Elts[0].(*ast.KeyValueExpr); keyed {
		return nil
	}
	t := f.pkg.TypesInfo.TypeOf(lit)
	if t == nil {
		return nil
	}
	if p, isPtr := t.Underlying().(*types.Pointer); isPtr {
		t = p.Elem() // &T{...} elided inside a []*T literal
	}
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}
	if mv := r.moved[posKey(r.w.fset, named.Origin().Obj().Pos())]; mv == nil || mv.kind != "top" {
		return nil
	}
	st, ok := named.Origin().Underlying().(*types.Struct)
	if !ok || len(lit.Elts) > st.NumFields() {
		return nil
	}
	return st
}
