package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// A record type whose methods are partly the store's work: the shape of a
// real package split (2026-12-06, 182 files), where moving every method with
// its type pulled half the package along.
var mpKeepFiles = map[string]string{
	"src/rec.go": `package src

// Rec is a record.
type Rec struct {
	ID   int
	note string
}

// Label is the record's own job.
func (r Rec) Label() string { return r.note }

// save belongs to the store, not to the record.
func (r *Rec) save(s *Store, tag string) bool {
	s.put(r.ID, r.note+tag)
	return true
}

func (r Rec) weight() int { return limit + r.ID }

func (Rec) kind() string { return "rec" }
`,
	"src/store.go": `package src

import "fmt"

const limit = 10

// Store keeps records.
type Store struct{ m map[int]string }

func (s *Store) put(id int, v string) {
	if s.m == nil {
		s.m = map[int]string{}
	}
	s.m[id] = v
}

// Run uses records.
func Run() string {
	s := &Store{}
	r := Rec{7, "n"}
	p := &r
	ok := r.save(s, "!")
	_ = p.save(s, "?")
	w := p.weight()
	list := []Rec{{1, "a"}, {2, "b"}}
	ptrs := []*Rec{{3, "c"}}
	return fmt.Sprint(ok, w, r.kind(), list[1].Label(), ptrs[0].weight(), s.m[7])
}
`,
	"src/src_test.go": `package src

import "testing"

func TestRun(t *testing.T) {
	if got := Run(); got != "true 17recb13n?" {
		t.Fatal(got)
	}
	if (Rec{4, "x"}).weight() != 14 {
		t.Fatal("weight")
	}
}
`,
}

const mpKeepAll = "Rec.save,Rec.weight,Rec.kind"

func TestMovePackageKeepMethodLeavesAFunctionBehind(t *testing.T) {
	dir := mpFixture(t, mpKeepFiles)
	out, err := mpMove(t, dir, "./src", "./dest", "Rec", "--keep-method", mpKeepAll)
	if err != nil {
		t.Fatalf("move: %v\n%s", err, out)
	}
	mpWant(t, "report", out, "method Rec.save -> func recSave (src/rec.go)", "Kept in the source package as functions (3)",
		"field Rec.note -> Rec.Note")
	rec := mpRead(t, dir, "src/rec.go")
	mpWant(t, "src/rec.go", rec,
		"func recSave(r *dest.Rec, s *Store, tag string) bool {",
		"s.put(r.ID, r.Note+tag)",
		"func recWeight(r dest.Rec) int { return limit + r.ID }",
		`func recKind(_ dest.Rec) string { return "rec" }`,
		"// save belongs to the store, not to the record.")
	mpDont(t, "src/rec.go", rec, "Label", "type Rec")
	store := mpRead(t, dir, "src/store.go")
	mpWant(t, "src/store.go", store,
		`ok := recSave(&r, s, "!")`,
		`_ = recSave(p, s, "?")`,
		"w := recWeight(*p)",
		"recKind(r)",
		"recWeight(*ptrs[0])")
	mpWant(t, "src test", mpRead(t, dir, "src/src_test.go"), `recWeight((dest.Rec{ID: 4, Note: "x"}))`)
	moved := mpRead(t, dir, "dest/rec.go")
	mpWant(t, "dest/rec.go", moved, "func (r Rec) Label() string { return r.Note }")
	mpDont(t, "dest/rec.go", moved, "save", "weight", "kind", "fixture/src")
	mpBuilds(t, dir)
	mpTests(t, dir)
}

func TestMovePackageKeysStructLiteralsThatStayBehind(t *testing.T) {
	dir := mpFixture(t, mpKeepFiles)
	out, err := mpMove(t, dir, "./src", "./dest", "Rec", "--keep-method", mpKeepAll)
	if err != nil {
		t.Fatalf("move: %v\n%s", err, out)
	}
	mpWant(t, "report", out, "Struct literals given field names: 5")
	mpWant(t, "src/store.go", mpRead(t, dir, "src/store.go"),
		`r := dest.Rec{ID: 7, Note: "n"}`,
		`list := []dest.Rec{{ID: 1, Note: "a"}, {ID: 2, Note: "b"}}`,
		`ptrs := []*dest.Rec{{ID: 3, Note: "c"}}`)
	mpBuilds(t, dir) // go vet reports an unkeyed literal of an imported struct
}

func TestMovePackageKeepMethodRefusals(t *testing.T) {
	files := map[string]string{
		"src/a.go": `package src

type T struct{ n int }

func (t T) helper() int { return t.n }

// Own calls the helper from code that moves.
func (t T) Own() int { return t.helper() }

func (t T) loose() int { return t.n }

func taken() {}

func (t T) clash() {}
`,
		"src/b.go": `package src

func Use() int {
	f := T{}.loose
	taken()
	T{}.clash()
	return f() + T{}.Own()
}
`,
	}
	for _, tc := range []struct{ keep, want string }{
		{"T.helper", "moved code calls helper, which --keep-method leaves in fixture/src (used at src/a.go:8:"},
		{"T.loose", "--keep-method T.loose: it is used as a value, not called (src/b.go:4:"},
		{"T.clash=taken", "--keep-method T.clash: taken already exists in fixture/src"},
		{"T.missing", "--keep-method T.missing: no such method on a type that is moving"},
		{"T", "--keep-method wants Type.Method or Type.Method=funcName"},
	} {
		dir := mpFixture(t, files)
		before := mpSnapshot(t, dir)
		_, err := mpMove(t, dir, "./src", "./dest", "T", "--keep-method", tc.keep)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("--keep-method %s: got %v, want an error containing %q", tc.keep, err, tc.want)
		}
		mpUnchanged(t, dir, before)
	}
}

var mpDepsFiles = map[string]string{
	"src/order.go": `package src

// Order is what moves.
type Order struct {
	St Status
	it item
}

// Total is the order's own job.
func (o Order) Total() int { return o.it.n * factor }

// First reads a field of a type that stays.
func (o Order) First(b Box) int { return b.inner }
`,
	"src/rest.go": `package src

// Status is used by Order and stays unless named.
type Status int

const (
	Open Status = iota
	Closed
)

type item struct{ n int }

const factor = 2

// Box stays; its field is unexported.
type Box struct{ inner int }

// Use is the rest of the package.
func Use() int { return Order{}.Total() + int(Closed) + Order{}.First(Box{}) }
`,
}

func TestMovePackageCycleRefusalNamesItsCauses(t *testing.T) {
	dir := mpFixture(t, mpDepsFiles)
	before := mpSnapshot(t, dir)
	// item, factor and Box named by hand: what is left is the exported Status.
	_, err := mpMove(t, dir, "./src", "./dest", "Order", "item", "factor", "Box")
	if err == nil {
		t.Fatal("moved despite the import cycle")
	}
	mpWant(t, "refusal", err.Error(), "import cycle: fixture/dest -> fixture/src -> fixture/dest",
		"moved code uses Status, declared at src/rest.go:4:6, which stays in fixture/src (first used at src/order.go:5:5, 1 use)",
		"--with-deps", "--keep-method")
	mpUnchanged(t, dir, before)
}

func TestMovePackageWithDepsAddsWhatTheMovedCodeNeeds(t *testing.T) {
	dir := mpFixture(t, mpDepsFiles)
	out, err := mpMove(t, dir, "./src", "./dest", "Order", "--with-deps", "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	// Box is added for its unexported field, which the moved code reads.
	mpWant(t, "dry run", out, "Added by --with-deps (4): Box, Status, factor, item")
	if out, err = mpMove(t, dir, "./src", "./dest", "Order", "--with-deps"); err != nil {
		t.Fatalf("move: %v\n%s", err, out)
	}
	rest := mpRead(t, dir, "src/rest.go")
	mpWant(t, "src/rest.go", rest, "Open dest.Status = iota", "dest.Order{}.First(dest.Box{})")
	mpDont(t, "src/rest.go", rest, "type Status", "type item", "const factor", "type Box")
	mpDont(t, "dest", mpRead(t, dir, "dest/order.go")+mpRead(t, dir, "dest/rest.go"), "fixture/src")
	mpBuilds(t, dir)
}

func TestMovePackageWithDepsStillRefusesWhatItCannotAdd(t *testing.T) {
	files := map[string]string{
		"src/a.go": `package src

type T struct{}

func (T) Get() int { return next() }
`,
		"src/b.go": `package src

import _ "embed"

//go:embed b.go
var self string

func next() int { return len(self) }
`,
	}
	dir := mpFixture(t, files)
	before := mpSnapshot(t, dir)
	_, err := mpMove(t, dir, "./src", "./dest", "T", "--with-deps")
	if err == nil || !strings.Contains(err.Error(), "go:embed") {
		t.Fatalf("got %v, want the go:embed refusal", err)
	}
	mpUnchanged(t, dir, before)
}

// A test that reads source files by name fails after a move that empties and
// removes one of them (seen 2026-12-06: "open onboard_engine.go: no such file").
func TestMovePackageWarnsWhenARemovedFileIsNamedInAString(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/rec.go": "package src\n\n// Rec moves.\ntype Rec struct{ N int }\n",
		"src/rest.go": `package src

// Files are read by a test.
var Files = []string{"rec.go", "rest.go"}

func Use() Rec { return Rec{} }
`,
	})
	oldErr := os.Stderr
	rd, wr, _ := os.Pipe()
	os.Stderr = wr
	_, err := mpMove(t, dir, "./src", "./dest", "Rec")
	wr.Close()
	os.Stderr = oldErr
	said, _ := io.ReadAll(rd)
	if err != nil {
		t.Fatal(err)
	}
	mpWant(t, "stderr", string(said), "warning: src/rest.go:4:22 names rec.go, which the move removes")
	mpDont(t, "stderr", string(said), "names rest.go")
}
