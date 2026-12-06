package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strings"
)

// mpDep is a top-level name of the source package that stays behind while
// code that moves uses it. An unexported one stops the move; exported ones
// make the destination import the source, which is the usual import cycle.
type mpDep struct {
	name     string
	declared string // position of the declaration
	usedAt   string // first use in moved code
	uses     int
	exported bool
}

// noteDep records that moved code uses a name that stays. A field or method
// of a staying type counts against that type.
func (r *mpRun) noteDep(ref mpRef) {
	name, pos := r.depOwner(ref.obj)
	if name == "" {
		return
	}
	r.addDep(name, r.w.position(pos), r.w.position(ref.id.Pos()))
}

// noteGroupName records a name that has to move with the others of its
// declaration.
func (r *mpRun) noteGroupName(id *ast.Ident) {
	r.addDep(id.Name, r.w.position(id.Pos()), r.w.position(id.Pos()))
}

func (r *mpRun) addDep(name, declared, usedAt string) {
	if r.deps == nil {
		r.deps = map[string]*mpDep{}
	}
	d := r.deps[name]
	if d == nil {
		d = &mpDep{name: name, declared: declared, usedAt: usedAt, exported: isExportedName(name)}
		r.deps[name] = d
	}
	d.uses++
}

// depOwner returns the top-level name to move so that obj moves: obj itself
// when it is top-level, the receiver type of a method, the struct type that
// declares a field.
func (r *mpRun) depOwner(obj types.Object) (string, token.Pos) {
	if isTopLevel(obj) {
		return obj.Name(), obj.Pos()
	}
	if fn, ok := obj.(*types.Func); ok {
		if named := recvNamed(fn); named != nil {
			return named.Obj().Name(), named.Obj().Pos()
		}
		return "", 0
	}
	p := r.w.fset.Position(obj.Pos())
	for _, f := range r.srcFiles() {
		if f.path != p.Filename {
			continue
		}
		for _, d := range f.syn.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, s := range gd.Specs {
				if ts, ok := s.(*ast.TypeSpec); ok && ts.Pos() <= obj.Pos() && obj.Pos() < ts.End() {
					return ts.Name.Name, ts.Name.Pos()
				}
			}
		}
	}
	return "", 0
}

// recvNamed returns the named type a method is declared on.
func recvNamed(fn *types.Func) *types.Named {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil
	}
	t := sig.Recv().Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, _ := t.(*types.Named)
	return named
}

// sortedDeps lists the recorded dependencies by name.
func (r *mpRun) sortedDeps() []*mpDep {
	out := make([]*mpDep, 0, len(r.deps))
	for _, d := range r.deps {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// missingDeps are the recorded dependencies that are not requested yet.
func (r *mpRun) missingDeps(names []string) []string {
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	var out []string
	for _, d := range r.sortedDeps() {
		if !have[d.name] {
			out = append(out, d.name)
		}
	}
	return out
}

// cycleCauses says which names make the destination import the source: the
// cycle message alone names two packages and not one line of code.
func (r *mpRun) cycleCauses() {
	for _, d := range r.sortedDeps() {
		if !d.exported {
			continue
		}
		r.problem("moved code uses %s, declared at %s, which stays in %s (first used at %s, %s); move it too (--with-deps adds every such name), keep the method that uses it behind (--keep-method), or turn the dependency around",
			d.name, d.declared, r.srcPath, d.usedAt, plural(d.uses, "use"))
	}
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// parseKeepMethods reads --keep-method values: "Type.Method" or
// "Type.Method=funcName", separated by commas.
func parseKeepMethods(v string) (map[string]string, error) {
	out := map[string]string{}
	if file, ok := strings.CutPrefix(v, "@"); ok {
		// @file: one Type.Method[=funcName] per word, # starts a comment.
		words, err := readNamesFile(file)
		if err != nil {
			return nil, err
		}
		v = strings.Join(words, ",")
	}
	for part := range strings.SplitSeq(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		spec, fn, _ := strings.Cut(part, "=")
		recv, method, ok := splitMethodName(spec)
		if !ok {
			return nil, usageErrorf("--keep-method wants Type.Method or Type.Method=funcName, got %q", part)
		}
		if fn == "" {
			fn = defaultKeptName(recv, method)
		}
		out[recv+"."+method] = fn
	}
	return out, nil
}

// defaultKeptName is the function a kept method becomes: ticketEdited for
// Ticket.edited.
func defaultKeptName(recv, method string) string {
	up, ok := exportedForm(method)
	if !ok {
		up = method
	}
	return strings.ToLower(recv[:1]) + recv[1:] + up
}
