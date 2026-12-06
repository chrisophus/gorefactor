package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// mpResult is the planned outcome of a move: new file contents by path.
type mpResult struct {
	contents map[string][]byte
	deleted  []string
	created  []string
	refs     int
	keyed    int
}

// build computes the new content of every file the move touches.
func (r *mpRun) build() (*mpResult, error) {
	r.makeGroups()
	edits := map[*mpFile]*mpFileEdit{}
	res := &mpResult{contents: map[string][]byte{}}
	for _, f := range r.w.files {
		edits[f] = r.fileEdits(f)
		res.refs += edits[f].refs
		res.keyed += edits[f].keyed
	}
	if len(r.problems) > 0 {
		return nil, nil
	}
	appended, err := r.groupTexts(edits)
	if err != nil {
		return nil, err
	}
	for _, f := range r.w.files {
		if err := r.finishFile(res, f, edits[f], appended); err != nil {
			return nil, err
		}
	}
	return res, r.finishNewDestFiles(res, edits, appended)
}

// mpAppend is moved code to add to one destination file.
type mpAppend struct {
	text    string
	imports []mpImport
	header  string
}

func (r *mpRun) groupTexts(edits map[*mpFile]*mpFileEdit) (map[string]*mpAppend, error) {
	out := map[string]*mpAppend{}
	for name, g := range r.groups {
		var parts []string
		header := ""
		for i, u := range g.units {
			parts = append(parts, strings.TrimSpace(r.unitText(u, edits[u.file])))
			h := constraintHeader(u.file.src)
			if i > 0 && h != header {
				return nil, usageErrorf("code for %s comes from files with different build constraints (%q and %q); use a different --to-file or move them separately", name, header, h)
			}
			header = h
		}
		out[name] = &mpAppend{text: strings.Join(parts, "\n\n"), imports: r.groupImports(g, edits), header: header}
	}
	return out, nil
}

// constraintHeader returns the build-constraint lines before the package clause.
func constraintHeader(src []byte) string {
	af, err := goparser.ParseFile(token.NewFileSet(), "x.go", src, goparser.ParseComments|goparser.PackageClauseOnly)
	if err != nil {
		return ""
	}
	var lines []string
	for _, cg := range af.Comments {
		if cg.End() > af.Package {
			break
		}
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:build") || strings.HasPrefix(c.Text, "// +build") {
				lines = append(lines, c.Text)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func (r *mpRun) finishFile(res *mpResult, f *mpFile, fe *mpFileEdit, appended map[string]*mpAppend) error {
	units := r.byFile[f]
	app := r.appendFor(f, appended)
	if len(fe.edits) == 0 && len(units) == 0 && app == nil && len(fe.add) == 0 {
		return nil
	}
	body := r.remaining(f, fe)
	adds := fe.add
	if app != nil {
		if constraintHeader(body) != app.header {
			return usageErrorf("destination file %s has different build constraints than the code moving into it; use --to-file", r.w.relPath(f.path))
		}
		body = append(append(body, "\n\n"...), app.text...)
		adds = append(append([]mpImport{}, adds...), app.imports...)
	}
	out, err := r.fixImports(body, adds, r.dropDots(f, fe, len(units) > 0))
	if err != nil {
		return fmt.Errorf("%s: %w", r.w.relPath(f.path), err)
	}
	if len(units) > 0 && isEmptyGoFile(out) {
		res.deleted = append(res.deleted, f.path)
		return nil
	}
	res.contents[f.path] = out
	return nil
}

// appendFor returns the moved code destined for f, when f is a destination file.
func (r *mpRun) appendFor(f *mpFile, appended map[string]*mpAppend) *mpAppend {
	if filepath.Dir(f.path) != r.dest.dir || !r.inDest(f) {
		return nil
	}
	return appended[filepath.Base(f.path)]
}

// finishNewDestFiles writes destination files that do not exist yet, and
// appends to destination files the loader did not see (build-excluded).
func (r *mpRun) finishNewDestFiles(res *mpResult, edits map[*mpFile]*mpFileEdit, appended map[string]*mpAppend) error {
	names := make([]string, 0, len(appended))
	for n := range appended {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(r.dest.dir, name)
		if _, done := res.contents[path]; done {
			continue
		}
		if r.loaded(path) {
			return usageErrorf("--to-file %s is an existing file of another package (an external test package?) in the destination; name a file of package %s", r.w.relPath(path), r.dest.pkg)
		}
		app := appended[name]
		base, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			head := ""
			if app.header != "" {
				head = app.header + "\n\n"
			}
			base = []byte(head + "package " + r.dest.pkg + "\n")
			res.created = append(res.created, path)
		} else if err != nil {
			return err
		} else if constraintHeader(base) != app.header {
			return usageErrorf("destination file %s has different build constraints than the code moving into it; use --to-file", r.w.relPath(path))
		}
		out, err := r.fixImports(append(append(base, "\n\n"...), app.text...), app.imports, nil)
		if err != nil {
			return fmt.Errorf("%s: %w", r.w.relPath(path), err)
		}
		res.contents[path] = out
	}
	return nil
}

func (r *mpRun) loaded(path string) bool {
	for _, f := range r.w.files {
		if f.path == path {
			return true
		}
	}
	return false
}

// dropDots lists dot-imported packages f no longer uses.
func (r *mpRun) dropDots(f *mpFile, fe *mpFileEdit, hasUnits bool) map[string]bool {
	drop := map[string]bool{}
	for _, imp := range f.syn.Imports {
		name, path := importSpecOf(imp)
		if name == "." && !fe.dotRest[path] && (hasUnits || path == r.srcPath) {
			drop[path] = true
		}
	}
	return drop
}

// fixImports adds the wanted imports and removes the ones the code no longer uses.
func (r *mpRun) fixImports(src []byte, adds []mpImport, dropDots map[string]bool) ([]byte, error) {
	fset := token.NewFileSet()
	af, err := goparser.ParseFile(fset, "x.go", src, goparser.ParseComments)
	if err != nil {
		return nil, parseErrorf("move would produce a malformed file: %v", err)
	}
	for _, a := range adds {
		astutil.AddNamedImport(fset, af, a.name, a.path)
	}
	used := map[string]bool{}
	ast.Inspect(af, func(n ast.Node) bool {
		if se, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := se.X.(*ast.Ident); ok {
				used[id.Name] = true
			}
		}
		return true
	})
	for _, imp := range append([]*ast.ImportSpec{}, af.Imports...) {
		name, path := importSpecOf(imp)
		switch name {
		case "_":
		case ".":
			if dropDots[path] {
				astutil.DeleteNamedImport(fset, af, name, path)
			}
		default:
			local := name
			if local == "" {
				local = r.w.localName(path)
			}
			if !used[local] {
				astutil.DeleteNamedImport(fset, af, name, path)
			}
		}
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, af); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// isEmptyGoFile reports whether src holds nothing but a package clause,
// imports and build constraints.
func isEmptyGoFile(src []byte) bool {
	af, err := goparser.ParseFile(token.NewFileSet(), "x.go", src, goparser.ParseComments)
	if err != nil || af.Doc != nil {
		return false
	}
	for _, d := range af.Decls {
		if gd, ok := d.(*ast.GenDecl); !ok || gd.Tok != token.IMPORT {
			return false
		}
	}
	for _, cg := range af.Comments {
		for _, c := range cg.List {
			if !strings.HasPrefix(c.Text, "//go:build") && !strings.HasPrefix(c.Text, "// +build") {
				return false
			}
		}
	}
	return true
}

// findCycle looks for an import cycle among module packages after the move.
func (r *mpRun) findCycle(res *mpResult) ([]string, error) {
	graph := map[string]map[string]bool{}
	for path, pkg := range r.packagesAfter(res) {
		src, ok := res.contents[path]
		if !ok {
			if src, ok = r.srcOf(path); !ok {
				continue
			}
		}
		af, err := goparser.ParseFile(token.NewFileSet(), path, src, goparser.ImportsOnly)
		if err != nil {
			return nil, err
		}
		for _, imp := range af.Imports {
			_, ip := importSpecOf(imp)
			r.addEdge(graph, pkg, ip)
		}
	}
	return detectCycle(graph), nil
}

// addEdge records from -> to when to is a package of this module.
func (r *mpRun) addEdge(graph map[string]map[string]bool, from, to string) {
	if to == from || (to != r.w.modPath && !strings.HasPrefix(to, r.w.modPath+"/")) {
		return
	}
	if graph[from] == nil {
		graph[from] = map[string]bool{}
	}
	graph[from][to] = true
}

// packagesAfter maps each non-external-test file that exists after the move
// to the package it belongs to.
func (r *mpRun) packagesAfter(res *mpResult) map[string]string {
	deleted := map[string]bool{}
	for _, d := range res.deleted {
		deleted[d] = true
	}
	files := map[string]string{}
	for _, f := range r.w.files {
		if !f.external && !deleted[f.path] {
			files[f.path] = f.pkg.PkgPath
		}
	}
	for p := range res.contents {
		if _, known := files[p]; !known && filepath.Dir(p) == r.dest.dir {
			files[p] = r.dest.path
		}
	}
	return files
}

func (r *mpRun) srcOf(path string) ([]byte, bool) {
	for _, f := range r.w.files {
		if f.path == path {
			return f.src, true
		}
	}
	return nil, false
}

// detectCycle returns one cycle of the graph as a closed path, or nil.
func detectCycle(graph map[string]map[string]bool) []string {
	d := &cycleSearch{graph: graph, state: map[string]int{}}
	for _, n := range sortedSet(graph) {
		if d.state[n] == 0 {
			if c := d.visit(n); c != nil {
				return c
			}
		}
	}
	return nil
}

type cycleSearch struct {
	graph map[string]map[string]bool
	state map[string]int // 0 new, 1 on the stack, 2 done
	stack []string
}

func sortedSet[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (d *cycleSearch) visit(n string) []string {
	d.state[n] = 1
	d.stack = append(d.stack, n)
	for _, m := range sortedSet(d.graph[n]) {
		if c := d.step(m); c != nil {
			return c
		}
	}
	d.stack = d.stack[:len(d.stack)-1]
	d.state[n] = 2
	return nil
}

func (d *cycleSearch) step(m string) []string {
	switch d.state[m] {
	case 1:
		i := len(d.stack) - 1
		for d.stack[i] != m {
			i--
		}
		return append(append([]string{}, d.stack[i:]...), m)
	case 0:
		return d.visit(m)
	}
	return nil
}
