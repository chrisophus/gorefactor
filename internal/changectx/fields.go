package changectx

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"
)

// fieldTargets returns the fields a struct change is limited to, as one
// declaration per field, or nil when the change is anything else.
//
// A reference to a type is evidence the change reaches that code only when the
// change alters what the reference means. Adding or editing a named field does
// not: on a real pull request that added one field to a struct most of the code
// base mentions, three quarters of the caller and test expansions were bodies
// that merely named the struct and never touched the field. For such a change
// the uses walk follows the fields. Every other change to a type keeps the type
// as the target: a changed `type` line, an embedded field (it changes the
// method set), a removed line, a type that is not a struct.
func (b *builder) fieldTargets(d *decl) []*decl {
	if d.kind != "type" || d.obj == nil || d.unit == nil || d.unit.pkg == nil ||
		d.unit.pkg.TypesInfo == nil {
		return nil
	}
	st := structOf(d)
	if st == nil || len(st.Fields.List) == 0 {
		return nil
	}
	ranges := b.ranges[d.rel]
	if b.deletesWithin(d) {
		return nil
	}
	line := func(p token.Pos) int { return d.unit.fset.Position(p).Line }
	if !changesOnNamedFields(d, st, line, ranges) {
		return nil
	}
	base := b.baseFieldShapes(d)
	moved := movedFields(st, base)
	// Non-nil even when empty: a struct whose lines only moved has no target,
	// which is different from a change that is not about fields.
	out := []*decl{}
	for _, f := range st.Fields.List {
		if !fieldChanged(f, line, ranges) {
			continue
		}
		if len(f.Names) == 0 {
			return nil
		}
		if unchangedAtBase(f, base, moved) {
			continue
		}
		for _, name := range f.Names {
			fd := fieldDecl(d, name)
			if fd == nil {
				return nil
			}
			out = append(out, fd)
		}
	}
	return out
}

// fieldShape is what a field means: its type and tag, with the white space
// between them normalised away.
type fieldShape struct{ typ, tag string }

func shapeOf(f *ast.Field) fieldShape {
	s := fieldShape{typ: types.ExprString(f.Type)}
	if f.Tag != nil {
		s.tag = f.Tag.Value
	}
	return s
}

// unchangedAtBase reports whether every name of the field exists at base with
// the same type and tag, so the changed line only moved or was re-aligned.
func unchangedAtBase(f *ast.Field, base *baseFields, moved map[string]bool) bool {
	if base == nil {
		return false
	}
	want := shapeOf(f)
	for _, name := range f.Names {
		if got, ok := base.shapes[name.Name]; !ok || got != want || moved[name.Name] {
			return false
		}
	}
	return true
}

// baseFields is the named fields of a struct at the base revision: their
// shapes and the order they were declared in.
type baseFields struct {
	shapes map[string]fieldShape
	order  []string
}

// movedFields names the fields present at base and now whose position among
// the fields common to both differs. Position matters to unkeyed composite
// literals and conversions, so a moved field is a changed one. Fields only
// added or removed do not count as moves.
func movedFields(st *ast.StructType, base *baseFields) map[string]bool {
	if base == nil {
		return nil
	}
	var now []string
	for _, f := range st.Fields.List {
		for _, n := range f.Names {
			if _, ok := base.shapes[n.Name]; ok {
				now = append(now, n.Name)
			}
		}
	}
	inNow := map[string]bool{}
	for _, n := range now {
		inNow[n] = true
	}
	var before []string
	for _, n := range base.order {
		if inNow[n] {
			before = append(before, n)
		}
	}
	moved := map[string]bool{}
	for i, n := range now {
		if i >= len(before) || before[i] != n {
			moved[n] = true
		}
	}
	return moved
}

// baseFieldShapes reads the named fields of the struct as it was at the base
// revision, or nil when that cannot be known (a new file, a parse failure).
func (b *builder) baseFieldShapes(d *decl) *baseFields {
	src, err := gitOutput(b.repo, "show", b.base+":"+d.rel)
	if err != nil {
		return nil
	}
	file, err := parser.ParseFile(token.NewFileSet(), d.rel, src, 0)
	if err != nil {
		return nil
	}
	st := findStruct(file, d.symbol)
	if st == nil {
		return nil
	}
	out := &baseFields{shapes: map[string]fieldShape{}}
	for _, f := range st.Fields.List {
		for _, n := range f.Names {
			out.shapes[n.Name] = shapeOf(f)
			out.order = append(out.order, n.Name)
		}
	}
	return out
}

// findStruct returns the top-level struct type declared under name in file, or nil.
func findStruct(file *ast.File, name string) *ast.StructType {
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == name {
				st, _ := ts.Type.(*ast.StructType)
				return st
			}
		}
	}
	return nil
}

// fieldDecl derives the declaration of one named field from its struct's.
func fieldDecl(d *decl, name *ast.Ident) *decl {
	obj := d.unit.pkg.TypesInfo.Defs[name]
	if obj == nil {
		return nil
	}
	fd := *d
	fd.symbol = d.symbol + "." + name.Name
	fd.scope = d.scope + "." + name.Name
	fd.exported = d.exported && name.IsExported()
	fd.obj = obj
	return &fd
}

// changesOnNamedFields reports whether every changed line of the declaration
// sits on a named field.
func changesOnNamedFields(d *decl, st *ast.StructType, line func(token.Pos) int, ranges []lineRange) bool {
	for _, r := range ranges {
		if r.end < d.start || r.start > d.end {
			continue
		}
		for l := max(r.start, d.start); l <= min(r.end, d.end); l++ {
			if !onNamedField(st, line, l) {
				return false
			}
		}
	}
	return true
}

// structOf finds the struct type a type declaration declares.
func structOf(d *decl) *ast.StructType {
	var found *ast.StructType
	ast.Inspect(d.unit.syntax, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != d.symbol {
			return found == nil
		}
		if st, ok := ts.Type.(*ast.StructType); ok && ts.Name.Pos() == d.obj.Pos() {
			found = st
		}
		return false
	})
	return found
}

// onNamedField reports whether a line sits inside a field of the struct,
// its doc comment and tag included, and that field is named. An embedded
// field is not a named one.
func onNamedField(st *ast.StructType, line func(token.Pos) int, l int) bool {
	for _, f := range st.Fields.List {
		start := line(f.Pos())
		if f.Doc != nil {
			start = line(f.Doc.Pos())
		}
		if l >= start && l <= line(f.End()) {
			return len(f.Names) > 0
		}
	}
	return false
}

func fieldChanged(f *ast.Field, line func(token.Pos) int, ranges []lineRange) bool {
	start, end := line(f.Pos()), line(f.End())
	for _, r := range ranges {
		if r.start <= end && start <= r.end {
			return true
		}
	}
	return false
}

// deletesWithin reports whether the diff removes more lines than it adds in a
// hunk that touches the declaration. A deletion has no working-tree span, so
// the ranges cannot say whether a field was dropped.
func (b *builder) deletesWithin(d *decl) bool {
	spans, ok := b.deletions[d.rel]
	if !ok {
		var err error
		spans, err = deletionRanges(b.repo, b.base, d.rel)
		if err != nil {
			// Unknown: take the conservative path.
			return true
		}
		if b.deletions == nil {
			b.deletions = map[string][]lineRange{}
		}
		b.deletions[d.rel] = spans
	}
	for _, r := range spans {
		if r.start <= d.end && d.start <= r.end {
			return true
		}
	}
	return false
}

// deletionRanges returns the working-tree spans of hunks that remove more
// lines than they add. A pure deletion is reported as the line it follows and
// the one after it, so a deletion at either edge of a declaration counts.
func deletionRanges(repo, base, path string) ([]lineRange, error) {
	out, err := gitOutput(repo, "diff", "-U0", "--no-color", base, "--", path)
	if err != nil {
		return nil, err
	}
	var spans []lineRange
	for l := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(l, "@@") {
			continue
		}
		removed, added := hunkCounts(l)
		if removed <= added {
			continue
		}
		head, ok := parseHunkHeader(l)
		if !ok {
			continue
		}
		spans = append(spans, lineRange{start: head.start, end: head.end + 1})
	}
	return spans, nil
}

// hunkCounts reads how many lines a hunk header removes and adds.
func hunkCounts(header string) (removed, added int) {
	fields := strings.Fields(header)
	if len(fields) < 3 {
		return 0, 0
	}
	count := func(s string) int {
		_, c, has := strings.Cut(s[1:], ",")
		if !has {
			return 1
		}
		n, err := strconv.Atoi(c)
		if err != nil {
			return 0
		}
		return n
	}
	return count(fields[1]), count(fields[2])
}
