package main

import (
	"bytes"
	"go/ast"
	"go/types"
	"sort"
	"strconv"
	"strings"
)

// mpImport is an import to add; name is empty for the package's own name.
type mpImport struct{ name, path string }

// mpEdit replaces src[start:end] with text.
type mpEdit struct {
	start, end int
	text       string
	moved      bool // inside code that moves
}

// mpFileEdit collects what must change in one file.
type mpFileEdit struct {
	edits    []mpEdit
	add      []mpImport
	dotRest  map[string]bool // dot-imported packages still used by code that stays
	dotMoved map[string]bool // ... used by code that moves
	destQual string
	refs     int
	keyed    int // struct literals given field names
}

// mpGroup is the code that lands in one destination file.
type mpGroup struct {
	name    string
	units   []*mpUnit
	srcQual string
	usesSrc bool
}

func (r *mpRun) makeGroups() {
	r.groups = map[string]*mpGroup{}
	for _, u := range r.units {
		g := r.groups[u.destFile]
		if g == nil {
			g = &mpGroup{name: u.destFile}
			r.groups[u.destFile] = g
		}
		g.units = append(g.units, u)
	}
}

// identNames lists every identifier spelled in f.
func identNames(f *mpFile) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(f.syn, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id != f.syn.Name {
			names[id.Name] = true
		}
		return true
	})
	return names
}

// pickQualifier returns the name to import a package by: base when free,
// otherwise a variation. The second result is true when it needs an alias.
func pickQualifier(base string, taken map[string]bool) (string, bool) {
	cand := base
	for i := 1; taken[cand]; i++ {
		cand = base + "pkg"
		if i > 1 {
			cand += strconv.Itoa(i)
		}
	}
	return cand, cand != base
}

// destQualifier returns the name f uses for the destination package, adding
// the import when f has none.
func (r *mpRun) destQualifier(f *mpFile, fe *mpFileEdit) string {
	for _, imp := range f.syn.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == r.dest.path && imp.Name == nil {
			return r.dest.pkg
		} else if p == r.dest.path && imp.Name.Name != "_" && imp.Name.Name != "." {
			return imp.Name.Name
		}
	}
	if fe.destQual != "" {
		return fe.destQual
	}
	taken := identNames(f)
	for _, n := range f.pkg.Types.Scope().Names() {
		taken[n] = true
	}
	q, alias := pickQualifier(r.dest.pkg, taken)
	fe.destQual = q
	imp := mpImport{path: r.dest.path}
	if alias {
		imp.name = q
	}
	fe.add = append(fe.add, imp)
	return q
}

// srcQualifier returns the name moved code uses for the source package.
func (r *mpRun) srcQualifier(f *mpFile, ref mpRef) string {
	u := r.unitAt(f, f.offset(r.w.fset, ref.id.Pos()))
	g := r.groups[u.destFile]
	if g.srcQual != "" {
		return g.srcQual
	}
	taken := map[string]bool{r.dest.pkg: true}
	for n := range r.dest.names {
		taken[n] = true
	}
	for _, mv := range r.moved {
		taken[mv.name] = true
	}
	for _, gu := range g.units {
		for n := range identNames(gu.file) {
			taken[n] = true
		}
	}
	q, _ := pickQualifier(r.w.localName(r.srcPath), taken)
	g.srcQual = q
	g.usesSrc = true
	return q
}

// newNameFor returns the name obj has after the move (exports applied).
func (r *mpRun) newNameFor(obj types.Object, key string) string {
	if n, ok := r.exports[key]; ok {
		return n
	}
	if v, ok := obj.(*types.Var); ok && v.IsField() && v.Embedded() {
		t := v.Type()
		if p, isPtr := t.(*types.Pointer); isPtr {
			t = p.Elem()
		}
		if nm, ok := t.(*types.Named); ok {
			if n, ok := r.exports[posKey(r.w.fset, nm.Origin().Obj().Pos())]; ok {
				return n
			}
		}
	}
	return obj.Name()
}

func (r *mpRun) fileEdits(f *mpFile) *mpFileEdit {
	fe := &mpFileEdit{dotRest: map[string]bool{}, dotMoved: map[string]bool{}}
	// Insertions first: applyEdits keeps the order of edits that start at the
	// same offset, and these go in front of a rewritten identifier.
	r.keptEdits(f, fe)
	r.keyLiterals(f, fe)
	r.walk(f, func(ref mpRef) { r.editRef(f, fe, ref) })
	return fe
}

// classify decides how a reference to obj must be spelled after the move:
// qual is a package qualifier to put in front, whole means the existing
// `pkg.Name` selector is replaced as a whole (the qualifier is dropped or swapped).
func (r *mpRun) classify(f *mpFile, fe *mpFileEdit, ref mpRef, mv *mpMovedObj) (qual string, whole bool) {
	if mv != nil {
		return r.classifyMoved(f, fe, ref, mv)
	}
	obj := ref.obj
	if !isTopLevel(obj) || !ref.inMoved {
		return "", false
	}
	switch {
	case ref.sel == nil && obj.Pkg().Path() == r.srcPath:
		return r.srcQualifier(f, ref), false
	case ref.sel != nil && obj.Pkg().Path() == r.dest.path:
		return "", true
	}
	return "", false
}

// classifyMoved handles a reference to a name that is moving.
func (r *mpRun) classifyMoved(f *mpFile, fe *mpFileEdit, ref mpRef, mv *mpMovedObj) (string, bool) {
	switch {
	case mv.kind != "top" || ref.inMoved:
		return "", false
	case !r.inDest(f):
		return r.destQualifier(f, fe), ref.sel != nil
	}
	return "", ref.sel != nil // inside the destination the qualifier goes away
}

func (r *mpRun) editRef(f *mpFile, fe *mpFileEdit, ref mpRef) {
	obj := ref.obj
	if _, isPkg := obj.(*types.PkgName); isPkg {
		return
	}
	key := posKey(r.w.fset, obj.Pos())
	qual, whole := r.classify(f, fe, ref, r.moved[key])
	if qual == "" && !whole && ref.sel == nil && isTopLevel(obj) && obj.Pkg().Path() != strings.TrimSuffix(f.pkg.PkgPath, "_test") {
		r.noteDot(fe, ref, obj.Pkg().Path())
	}
	newName := r.newNameFor(obj, key)
	if qual == "" && !whole && newName == ref.id.Name {
		return
	}
	fset := r.w.fset
	start, end := f.offset(fset, ref.id.Pos()), f.offset(fset, ref.id.End())
	text := newName
	if whole {
		start = f.offset(fset, ref.sel.Pos())
	}
	if qual != "" {
		text = qual + "." + newName
	}
	fe.edits = append(fe.edits, mpEdit{start: start, end: end, text: text, moved: ref.inMoved})
	fe.refs++
}

func (r *mpRun) noteDot(fe *mpFileEdit, ref mpRef, path string) {
	if ref.inMoved {
		fe.dotMoved[path] = true
	} else {
		fe.dotRest[path] = true
	}
}

// applyEdits applies non-overlapping edits to src.
func applyEdits(src []byte, edits []mpEdit) []byte {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var out bytes.Buffer
	pos := 0
	for _, e := range edits {
		if e.start < pos {
			continue
		}
		out.Write(src[pos:e.start])
		out.WriteString(e.text)
		pos = e.end
	}
	out.Write(src[pos:])
	return out.Bytes()
}

// render returns src[from:to] with the edits inside that range applied.
func render(src []byte, from, to int, edits []mpEdit) []byte {
	var in []mpEdit
	for _, e := range edits {
		if e.start >= from && e.end <= to {
			e.start -= from
			e.end -= from
			in = append(in, e)
		}
	}
	return applyEdits(src[from:to], in)
}

func (r *mpRun) unitText(u *mpUnit, fe *mpFileEdit) string {
	src := u.file.src
	if u.prefix == "" {
		return string(render(src, u.start, u.end, fe.edits))
	}
	return string(render(src, u.start, u.textFrom, fe.edits)) + u.prefix + string(render(src, u.textFrom, u.end, fe.edits))
}

// remaining returns the file with its moved units cut out and references rewritten.
func (r *mpRun) remaining(f *mpFile, fe *mpFileEdit) []byte {
	var edits []mpEdit
	for _, e := range fe.edits {
		if !e.moved {
			edits = append(edits, e)
		}
	}
	for _, u := range r.byFile[f] {
		end := u.end
		if end < len(f.src) && f.src[end] == '\n' {
			end++
		}
		edits = append(edits, mpEdit{start: u.start, end: end})
	}
	return applyEdits(f.src, edits)
}

// importSpecOf returns the name and path of an import spec.
func importSpecOf(imp *ast.ImportSpec) (name, path string) {
	path, _ = strconv.Unquote(imp.Path.Value)
	if imp.Name != nil {
		name = imp.Name.Name
	}
	return name, path
}

// groupImports lists the imports a destination file needs: those of the
// source files it receives code from, plus the source package when used.
func (r *mpRun) groupImports(g *mpGroup, edits map[*mpFile]*mpFileEdit) []mpImport {
	seen := map[mpImport]bool{}
	var out []mpImport
	add := func(i mpImport) {
		if !seen[i] {
			seen[i] = true
			out = append(out, i)
		}
	}
	for _, u := range g.units {
		for _, imp := range u.file.syn.Imports {
			name, path := importSpecOf(imp)
			if name == "_" || (name == "." && (!edits[u.file].dotMoved[path] || path == r.dest.path)) {
				continue
			}
			add(mpImport{name: name, path: path})
		}
	}
	if g.usesSrc {
		q := g.srcQual
		imp := mpImport{path: r.srcPath}
		if q != r.w.localName(r.srcPath) {
			imp.name = q
		}
		add(imp)
	}
	return out
}
