package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// mpOptions are the command's flags.
type mpOptions struct {
	pkgName  string // --package
	toFile   string // --to-file
	noExport bool   // --no-export
	withDeps bool   // --with-deps
	// keep maps "Type.Method" to the name of the function it becomes in the
	// source package (--keep-method).
	keep map[string]string
}

// mpUnit is one piece of source that moves: a whole declaration, one spec of a
// grouped declaration, or a method.
type mpUnit struct {
	name       string // "Foo" or "T.M"
	kind       string // type, func, var, const, method
	file       *mpFile
	start, end int    // byte range including doc comment and trailing comment
	textFrom   int    // offset of the spec text when prefix is set
	prefix     string // "type " etc. for one spec taken out of a group
	destFile   string // file name in the destination directory
}

// mpMovedObj describes a declared name that moves (a top-level name, a field
// of a moved struct, or a method).
type mpMovedObj struct {
	name  string
	kind  string // top, field, method, ifacemethod
	owner string // owning type for fields and methods
	file  *mpFile
}

// mpRun is the state of one move-package operation.
type mpRun struct {
	w       *mpWorld
	opts    mpOptions
	srcPath string
	srcDir  string
	dest    mpDest

	units     []*mpUnit
	byFile    map[*mpFile][]*mpUnit
	groups    map[string]*mpGroup
	moved     map[string]*mpMovedObj
	members   map[string]map[string]bool
	problems  []string
	exports   map[string]string // position key -> exported name
	exportOut []mpExport

	mpStaying
}

// mpStaying is what a run knows about the code that does not move.
type mpStaying struct {
	deps  map[string]*mpDep  // names that stay behind and that the moved code uses
	kept  map[string]*mpKept // position key of a kept method -> its function
	added []string           // names --with-deps added to the request
}

// mpExport records one rename to the exported form.
type mpExport struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

func (r *mpRun) problem(format string, a ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, a...))
}

// srcFiles are the files of the source package (not its external test package).
func (r *mpRun) srcFiles() []*mpFile {
	var out []*mpFile
	for _, f := range r.w.files {
		if f.pkg.PkgPath == r.srcPath && !f.external {
			out = append(out, f)
		}
	}
	return out
}

func (r *mpRun) inDest(f *mpFile) bool { return f.pkg.PkgPath == r.dest.path }

// topDecl is a candidate for a requested name.
type topDecl struct {
	file *mpFile
	fd   *ast.FuncDecl
	gd   *ast.GenDecl
	spec ast.Spec
}

func (r *mpRun) indexTopLevel() (map[string]topDecl, []string) {
	idx := map[string]topDecl{}
	for _, f := range r.srcFiles() {
		for _, d := range f.syn.Decls {
			indexDecl(idx, f, d)
		}
	}
	names := make([]string, 0, len(idx))
	for n := range idx {
		names = append(names, n)
	}
	sort.Strings(names)
	return idx, names
}

func indexDecl(idx map[string]topDecl, f *mpFile, d ast.Decl) {
	add := func(n string, t topDecl) {
		if n != "_" && n != "init" {
			idx[n] = t
		}
	}
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Recv == nil {
			add(d.Name.Name, topDecl{file: f, fd: d})
		}
	case *ast.GenDecl:
		for _, s := range d.Specs {
			for _, id := range mpSpecNames(s) {
				add(id.Name, topDecl{file: f, gd: d, spec: s})
			}
		}
	}
}

func mpSpecNames(s ast.Spec) []*ast.Ident {
	switch s := s.(type) {
	case *ast.TypeSpec:
		return []*ast.Ident{s.Name}
	case *ast.ValueSpec:
		return s.Names
	}
	return nil
}

// resolve turns the requested names into units and the set of moved objects.
func (r *mpRun) resolve(names []string) error {
	idx, all := r.indexTopLevel()
	picked := map[*ast.GenDecl]map[ast.Spec]bool{}
	var pickedFuncs []topDecl
	explicitMethods := map[string]bool{}
	for _, n := range names {
		if recv, m, ok := splitMethodName(n); ok {
			explicitMethods[recv+"."+m] = true
			continue
		}
		t, ok := idx[n]
		if !ok {
			return notFoundError(fmt.Sprintf("declaration %q not found in package %s", n, r.srcPath), n, all)
		}
		if t.fd != nil {
			pickedFuncs = append(pickedFuncs, t)
			continue
		}
		if picked[t.gd] == nil {
			picked[t.gd] = map[ast.Spec]bool{}
		}
		picked[t.gd][t.spec] = true
	}
	requested := map[string]bool{}
	for _, n := range names {
		requested[n] = true
	}
	for _, t := range pickedFuncs {
		r.addFuncUnit(t.file, t.fd, "func")
	}
	r.addGenUnits(picked, requested)
	r.addMethodUnits(explicitMethods)
	r.finishUnits()
	return nil
}

func splitMethodName(n string) (recv, method string, ok bool) {
	i := strings.IndexAny(n, ".:")
	if i <= 0 || i == len(n)-1 {
		return "", "", false
	}
	return n[:i], n[i+1:], true
}

// declRange returns the byte range of a node together with its doc comment
// and a trailing comment on the same line.
func (f *mpFile) declRange(fset *token.FileSet, doc *ast.CommentGroup, pos, end token.Pos, trailing *ast.CommentGroup) (int, int) {
	start := f.offset(fset, pos)
	if doc != nil && doc.Pos() < pos {
		start = f.offset(fset, doc.Pos())
	}
	e := f.offset(fset, end)
	if trailing != nil && trailing.End() > end {
		e = f.offset(fset, trailing.End())
	}
	return start, e
}

func (r *mpRun) addFuncUnit(f *mpFile, fd *ast.FuncDecl, kind string) {
	s, e := f.declRange(r.w.fset, fd.Doc, fd.Pos(), fd.End(), nil)
	name := fd.Name.Name
	if fd.Recv != nil {
		name = recvName(fd) + "." + name
	}
	r.units = append(r.units, &mpUnit{name: name, kind: kind, file: f, start: s, end: e})
	r.moved[posKey(r.w.fset, fd.Name.Pos())] = &mpMovedObj{name: fd.Name.Name, kind: "top", file: f}
	if fd.Recv != nil {
		owner := recvName(fd)
		r.moved[posKey(r.w.fset, fd.Name.Pos())] = &mpMovedObj{name: fd.Name.Name, kind: "method", owner: owner, file: f}
		r.addMember(owner, fd.Name.Name)
	}
}

func (r *mpRun) addMember(owner, name string) {
	if r.members[owner] == nil {
		r.members[owner] = map[string]bool{}
	}
	r.members[owner][name] = true
}

func (r *mpRun) addGenUnits(picked map[*ast.GenDecl]map[ast.Spec]bool, requested map[string]bool) {
	for _, f := range r.srcFiles() {
		for _, d := range f.syn.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || picked[gd] == nil {
				continue
			}
			r.addGenDeclUnits(f, gd, picked[gd], requested)
		}
	}
}

func (r *mpRun) addGenDeclUnits(f *mpFile, gd *ast.GenDecl, sel map[ast.Spec]bool, requested map[string]bool) {
	for _, s := range gd.Specs {
		if !sel[s] {
			continue
		}
		for _, id := range mpSpecNames(s) {
			if !requested[id.Name] && id.Name != "_" {
				r.noteGroupName(id)
				r.problem("%s is declared together with other names in one declaration (%s); name all of them", id.Name, r.w.position(id.Pos()))
			}
		}
	}
	if gd.Tok == token.CONST && len(sel) < len(gd.Specs) && constGroupIsImplicit(gd) {
		for _, s := range gd.Specs {
			for _, id := range mpSpecNames(s) {
				if !requested[id.Name] && id.Name != "_" {
					r.noteGroupName(id)
				}
			}
		}
		r.problem("%s: constants in this group depend on each other (iota or repeated values); name every constant of the group", r.w.position(gd.Pos()))
	}
	kind := strings.ToLower(gd.Tok.String())
	if len(sel) == len(gd.Specs) {
		trailing := singleSpecTrailing(gd)
		s, e := f.declRange(r.w.fset, gd.Doc, gd.Pos(), gd.End(), trailing)
		r.units = append(r.units, &mpUnit{name: genName(gd), kind: kind, file: f, start: s, end: e})
	} else {
		for _, s := range gd.Specs {
			if sel[s] {
				r.addSpecUnit(f, gd, s, kind)
			}
		}
	}
	for _, s := range gd.Specs {
		if sel[s] {
			r.addSpecObjects(f, s)
		}
	}
}

// singleSpecTrailing returns the trailing comment of an unparenthesized
// single-spec declaration, which belongs to the spec rather than the GenDecl.
func singleSpecTrailing(gd *ast.GenDecl) *ast.CommentGroup {
	if gd.Lparen.IsValid() || len(gd.Specs) != 1 {
		return nil
	}
	switch sp := gd.Specs[0].(type) {
	case *ast.TypeSpec:
		return sp.Comment
	case *ast.ValueSpec:
		return sp.Comment
	}
	return nil
}

func (r *mpRun) addSpecUnit(f *mpFile, gd *ast.GenDecl, s ast.Spec, kind string) {
	var doc, trailing *ast.CommentGroup
	switch s := s.(type) {
	case *ast.TypeSpec:
		doc, trailing = s.Doc, s.Comment
	case *ast.ValueSpec:
		doc, trailing = s.Doc, s.Comment
	}
	st, e := f.declRange(r.w.fset, doc, s.Pos(), s.End(), trailing)
	r.units = append(r.units, &mpUnit{name: mpSpecNames(s)[0].Name, kind: kind, file: f, start: st, end: e,
		textFrom: f.offset(r.w.fset, s.Pos()), prefix: gd.Tok.String() + " "})
}

func genName(gd *ast.GenDecl) string {
	var names []string
	for _, s := range gd.Specs {
		for _, id := range mpSpecNames(s) {
			names = append(names, id.Name)
		}
	}
	return strings.Join(names, ", ")
}

// constGroupIsImplicit reports whether specs of a const group rely on iota or
// on the previous spec's expression, so they cannot move one by one.
func constGroupIsImplicit(gd *ast.GenDecl) bool {
	for i, s := range gd.Specs {
		vs := s.(*ast.ValueSpec)
		if len(vs.Values) == 0 && i > 0 {
			return true
		}
		for _, v := range vs.Values {
			found := false
			ast.Inspect(v, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "iota" {
					found = true
				}
				return !found
			})
			if found {
				return true
			}
		}
	}
	return false
}

func (r *mpRun) addSpecObjects(f *mpFile, s ast.Spec) {
	for _, id := range mpSpecNames(s) {
		r.moved[posKey(r.w.fset, id.Pos())] = &mpMovedObj{name: id.Name, kind: "top", file: f}
	}
	ts, ok := s.(*ast.TypeSpec)
	if !ok {
		return
	}
	switch t := ts.Type.(type) {
	case *ast.StructType:
		for _, fld := range t.Fields.List {
			for _, id := range fld.Names {
				r.moved[posKey(r.w.fset, id.Pos())] = &mpMovedObj{name: id.Name, kind: "field", owner: ts.Name.Name, file: f}
				r.addMember(ts.Name.Name, id.Name)
			}
		}
	case *ast.InterfaceType:
		for _, m := range t.Methods.List {
			for _, id := range m.Names {
				r.moved[posKey(r.w.fset, id.Pos())] = &mpMovedObj{name: id.Name, kind: "ifacemethod", owner: ts.Name.Name, file: f}
				r.addMember(ts.Name.Name, id.Name)
			}
		}
	}
}

// addMethodUnits moves every method of every moved type, and checks that no
// method would be left behind or moved without its receiver type.
func (r *mpRun) addMethodUnits(explicit map[string]bool) {
	movedTypes := map[string]*mpFile{}
	for _, u := range r.units {
		if u.kind == "type" {
			for n := range strings.SplitSeq(u.name, ", ") {
				movedTypes[n] = u.file
			}
		}
	}
	have := map[string]bool{}
	for _, u := range r.units {
		have[u.name] = true
	}
	for _, f := range r.srcFiles() {
		for _, d := range f.syn.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil {
				continue
			}
			r.considerMethod(f, fd, movedTypes, explicit, have)
		}
	}
	for key := range explicit {
		recv, _, _ := strings.Cut(key, ".")
		if movedTypes[recv] == nil && !r.methodSeen(key) {
			r.problem("method %s not found in package %s", key, r.srcPath)
		}
	}
}

func (r *mpRun) methodSeen(key string) bool {
	for _, f := range r.srcFiles() {
		for _, d := range f.syn.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && recvName(fd)+"."+fd.Name.Name == key {
				return true
			}
		}
	}
	return false
}

func (r *mpRun) considerMethod(f *mpFile, fd *ast.FuncDecl, movedTypes map[string]*mpFile, explicit, have map[string]bool) {
	recv := recvName(fd)
	name := recv + "." + fd.Name.Name
	typeFile, typeMoves := movedTypes[recv]
	if _, keep := r.opts.keep[name]; keep && typeMoves {
		r.keepMethod(f, fd, name)
		return
	}
	switch {
	case !typeMoves && explicit[name]:
		r.problem("method %s would be separated from its receiver type %s, which is not being moved (%s)", name, recv, r.w.position(fd.Pos()))
	case !typeMoves, have[name]:
	case f.isTest() && !typeFile.isTest() && !explicit[name]:
		r.problem("method %s is declared in a test file (%s) and moved only when named; it would be separated from %s. Name it as %s too", name, r.w.position(fd.Pos()), recv, name)
	default:
		r.addFuncUnit(f, fd, "method")
	}
}

// finishUnits assigns destination files and sorts units for stable output.
func (r *mpRun) finishUnits() {
	for _, u := range r.units {
		u.destFile = filepath.Base(u.file.path)
		if r.opts.toFile != "" {
			u.destFile = r.opts.toFile
		}
		r.byFile[u.file] = append(r.byFile[u.file], u)
		r.checkUnit(u)
	}
	sort.SliceStable(r.units, func(i, j int) bool {
		a, b := r.units[i], r.units[j]
		if a.file.path != b.file.path {
			return a.file.path < b.file.path
		}
		return a.start < b.start
	})
	for _, us := range r.byFile {
		sort.Slice(us, func(i, j int) bool { return us[i].start < us[j].start })
	}
}

func (r *mpRun) checkUnit(u *mpUnit) {
	text := u.file.src[u.start:u.end]
	if bytes.Contains(text, []byte("//go:embed")) {
		r.problem("%s uses //go:embed, which cannot move to another directory (%s)", u.name, r.w.relPath(u.file.path))
	}
	for _, imp := range u.file.syn.Imports {
		if imp.Path.Value == `"C"` {
			r.problem("%s is in a cgo file (%s); cgo files cannot be split by move-package", u.name, r.w.relPath(u.file.path))
			break
		}
	}
	if u.file.isTest() != strings.HasSuffix(u.destFile, "_test.go") {
		r.problem("%s is in %s, so the destination file %s must %sbe a _test.go file", u.name,
			r.w.relPath(u.file.path), u.destFile, map[bool]string{true: "", false: "not "}[u.file.isTest()])
	}
}

// exportedForm returns name with its first letter upper-cased.
func exportedForm(name string) (string, bool) {
	rn, size := utf8.DecodeRuneInString(name)
	if !unicode.IsLetter(rn) {
		return "", false
	}
	up := unicode.ToUpper(rn)
	if up == rn {
		return "", false
	}
	return string(up) + name[size:], true
}

func isExportedName(name string) bool {
	rn, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(rn)
}
