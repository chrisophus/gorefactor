package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"

	"golang.org/x/tools/go/packages"
)

// smDecl is one top-level declaration of the package being mapped.
type smDecl struct {
	Name  string
	File  string
	Kind  string // func, method, type, var, const
	Lines int

	node  ast.Node
	objs  []types.Object
	edges map[int]bool
	// recvType is the index of the receiver's type declaration (methods only), or -1.
	recvType int
	// methods lists the declared methods of a type declaration.
	methods []int
}

// smGraph is the reference graph between a package's top-level declarations.
type smGraph struct {
	PkgName string
	Decls   []*smDecl
	// ifaceMethodNames are method names that make a method reachable together
	// with its receiver type (interface methods may be called dynamically).
	ifaceMethodNames map[string]bool
}

// stdInterfaceMethods are method names of common standard-library interfaces.
var stdInterfaceMethods = []string{
	"ServeHTTP", "Error", "String", "Read", "Write", "Close",
	"MarshalJSON", "UnmarshalJSON", "MarshalYAML", "UnmarshalYAML",
	"MarshalText", "UnmarshalText", "Unwrap", "Is", "As",
	"Len", "Less", "Swap", "Push", "Pop", "Scan", "Value",
	"Format", "GoString", "WriteTo", "ReadFrom", "Seek", "Flush",
}

// loadSplitMapGraph type-checks the package in dir and builds its reference graph.
func loadSplitMapGraph(dir string) (*smGraph, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedCompiledGoFiles |
			packages.NeedDeps | packages.NeedImports,
		Dir: abs,
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return nil, fmt.Errorf("load package: %w", err)
	}
	if len(pkgs) != 1 {
		return nil, fmt.Errorf("expected one package in %s, found %d", dir, len(pkgs))
	}
	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		return nil, fmt.Errorf("package %s does not type-check: %s", dir, pkg.Errors[0])
	}
	return buildSplitMapGraph(pkg), nil
}

func buildSplitMapGraph(pkg *packages.Package) *smGraph {
	g := &smGraph{PkgName: pkg.Name, ifaceMethodNames: map[string]bool{}}
	for _, n := range stdInterfaceMethods {
		g.ifaceMethodNames[n] = true
	}
	for _, f := range pkg.Syntax {
		g.collectFileDecls(pkg, f)
	}
	owner := g.ownerIndex(pkg)
	g.collectInterfaceNames()
	for i, d := range g.Decls {
		d.edges = g.declEdges(pkg, i, owner)
	}
	g.linkMethods(owner)
	return g
}

func (g *smGraph) collectFileDecls(pkg *packages.Package, f *ast.File) {
	file := filepath.Base(pkg.Fset.Position(f.Pos()).Filename)
	add := func(name, kind string, node ast.Node, start, end token.Pos, objs []types.Object) {
		lines := pkg.Fset.Position(end).Line - pkg.Fset.Position(start).Line + 1
		g.Decls = append(g.Decls, &smDecl{Name: name, File: file, Kind: kind, Lines: lines,
			node: node, objs: objs, recvType: -1})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			name, kind := d.Name.Name, "func"
			if d.Recv != nil {
				name, kind = recvName(d)+"."+name, "method"
			}
			add(name, kind, d, docStart(d.Doc, d.Pos()), d.End(), objsOf(pkg, d.Name))
		case *ast.GenDecl:
			g.collectGenDecl(pkg, d, add)
		}
	}
}

func (g *smGraph) collectGenDecl(pkg *packages.Package, d *ast.GenDecl,
	add func(string, string, ast.Node, token.Pos, token.Pos, []types.Object)) {
	if d.Tok == token.IMPORT {
		return
	}
	for _, spec := range d.Specs {
		start, end, doc := spec.Pos(), spec.End(), specDoc(spec)
		if !d.Lparen.IsValid() { // a lone spec owns the whole declaration
			start, end, doc = d.Pos(), d.End(), d.Doc
		}
		start = docStart(doc, start)
		switch s := spec.(type) {
		case *ast.TypeSpec:
			add(s.Name.Name, "type", spec, start, end, objsOf(pkg, s.Name))
		case *ast.ValueSpec:
			kind := "var"
			if d.Tok == token.CONST {
				kind = "const"
			}
			add(s.Names[0].Name, kind, spec, start, end, objsOf(pkg, s.Names...))
		}
	}
}

func specDoc(spec ast.Spec) *ast.CommentGroup {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return s.Doc
	case *ast.ValueSpec:
		return s.Doc
	}
	return nil
}

func docStart(doc *ast.CommentGroup, pos token.Pos) token.Pos {
	if doc != nil && doc.Pos() < pos {
		return doc.Pos()
	}
	return pos
}

func objsOf(pkg *packages.Package, ids ...*ast.Ident) []types.Object {
	var out []types.Object
	for _, id := range ids {
		if o := pkg.TypesInfo.Defs[id]; o != nil {
			out = append(out, o)
		}
	}
	return out
}

// recvName returns the receiver's base type name of a method declaration.
func recvName(d *ast.FuncDecl) string {
	e := d.Recv.List[0].Type
	for {
		switch t := e.(type) {
		case *ast.StarExpr:
			e = t.X
		case *ast.ParenExpr:
			e = t.X
		case *ast.IndexExpr:
			e = t.X
		case *ast.IndexListExpr:
			e = t.X
		case *ast.Ident:
			return t.Name
		default:
			return "?"
		}
	}
}

// ownerIndex maps every object a declaration owns to its index. Struct fields
// and interface methods belong to the type that declares them.
func (g *smGraph) ownerIndex(pkg *packages.Package) map[types.Object]int {
	owner := map[types.Object]int{}
	for i, d := range g.Decls {
		for _, o := range d.objs {
			owner[o] = i
		}
		ts, ok := d.node.(*ast.TypeSpec)
		if !ok {
			continue
		}
		ast.Inspect(ts.Type, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if o := pkg.TypesInfo.Defs[id]; isMemberObj(o) {
					owner[o] = i
				}
			}
			return true
		})
	}
	return owner
}

func isMemberObj(o types.Object) bool {
	switch v := o.(type) {
	case *types.Var:
		return v.IsField()
	case *types.Func:
		return true
	}
	return false
}

func (g *smGraph) collectInterfaceNames() {
	for _, d := range g.Decls {
		if d.Kind != "type" || len(d.objs) == 0 {
			continue
		}
		if iface, ok := d.objs[0].Type().Underlying().(*types.Interface); ok {
			for i := 0; i < iface.NumMethods(); i++ {
				g.ifaceMethodNames[iface.Method(i).Name()] = true
			}
		}
	}
}

// declEdges returns the declarations that declaration i uses.
func (g *smGraph) declEdges(pkg *packages.Package, i int, owner map[types.Object]int) map[int]bool {
	edges := map[int]bool{}
	ast.Inspect(g.Decls[i].node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if j, ok := owner[originObj(pkg.TypesInfo.Uses[id])]; ok && j != i {
			edges[j] = true
		}
		return true
	})
	return edges
}

func originObj(o types.Object) types.Object {
	switch v := o.(type) {
	case *types.Func:
		return v.Origin()
	case *types.Var:
		return v.Origin()
	}
	return o
}

// linkMethods records, for each method declaration, its receiver type.
func (g *smGraph) linkMethods(owner map[types.Object]int) {
	for i, d := range g.Decls {
		if d.Kind != "method" || len(d.objs) == 0 {
			continue
		}
		fn, ok := d.objs[0].(*types.Func)
		if !ok {
			continue
		}
		t := fn.Type().(*types.Signature).Recv().Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if named, ok := t.(*types.Named); ok {
			if j, ok := owner[named.Origin().Obj()]; ok {
				d.recvType = j
				g.Decls[j].methods = append(g.Decls[j].methods, i)
			}
		}
	}
}

// reach returns the declarations reachable from the start declarations. A
// reached type also reaches its methods that implement interface methods.
func (g *smGraph) reach(starts []int) map[int]bool {
	seen := map[int]bool{}
	work := append([]int(nil), starts...)
	for len(work) > 0 {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		if seen[i] {
			continue
		}
		seen[i] = true
		d := g.Decls[i]
		for j := range d.edges {
			work = append(work, j)
		}
		for _, m := range d.methods {
			if g.ifaceMethodNames[methodBase(g.Decls[m].Name)] {
				work = append(work, m)
			}
		}
	}
	return seen
}

func methodBase(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			return name[i+1:]
		}
	}
	return name
}

// find returns the indexes of declarations named name ("Func" or "Type.Method";
// "Type:Method" is accepted too).
func (g *smGraph) find(name string) []int {
	var out []int
	for i, d := range g.Decls {
		if d.Name == name {
			out = append(out, i)
		}
	}
	return out
}

func (g *smGraph) names() []string {
	out := make([]string, 0, len(g.Decls))
	for _, d := range g.Decls {
		out = append(out, d.Name)
	}
	sort.Strings(out)
	return out
}
