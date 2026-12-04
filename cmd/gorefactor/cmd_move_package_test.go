package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var mpThingFiles = map[string]string{
	"src/thing.go": `package src

// Thing is a thing.
type Thing struct {
	Name  string
	count int
}

// New makes a Thing.
func New(n string) *Thing { return &Thing{Name: n} }

// Total is the count.
func (t *Thing) Total() int { return t.count }

func (t *Thing) bump() { t.count++ }

// Inc counts.
func (t *Thing) Inc() { t.bump() }
`,
	"src/use.go": `package src

import "strings"

// Local uses the moved code from the source package.
func Local() string {
	t := New("x")
	t.Inc()
	return strings.ToUpper(t.Name) + string(rune('0'+countOf(t)))
}

func countOf(t *Thing) int { return t.count }
`,
	"src/src_test.go": `package src

import "testing"

func TestLocal(t *testing.T) {
	if Local() != "X1" {
		t.Fatal(Local())
	}
	if New("y").Total() != 0 {
		t.Fatal("total")
	}
}
`,
	"src/ext_test.go": `package src_test

import (
	"testing"

	"fixture/src"
)

func TestExt(t *testing.T) {
	var th *src.Thing = src.New("e")
	if th.Name != "e" || src.Local() != "X1" {
		t.Fatal("ext")
	}
}
`,
	"a/a.go": `package a

import "fixture/src"

func A() string {
	t := src.New("a")
	t.Inc()
	return t.Name
}
`,
	"b/b.go": `package b

import s "fixture/src"

var _ s.Thing

func B() *s.Thing { return s.New("b") }
`,
	"c/c.go": `package c

import . "fixture/src"

func C() *Thing { _ = Local(); return New("c") }
`,
}

func TestMovePackageTypeWithMethodsAndFieldsAcrossPackages(t *testing.T) {
	dir := mpFixture(t, mpThingFiles)
	out, err := mpMove(t, dir, "src", "dest", "Thing", "New")
	if err != nil {
		t.Fatalf("move-package: %v", err)
	}
	mpBuilds(t, dir)
	mpWant(t, "output", out, "Thing.count -> Thing.Count", "type Thing: src/thing.go -> dest/thing.go", "references rewritten")

	dest := mpRead(t, dir, "dest/thing.go")
	mpWant(t, "dest/thing.go", dest, "package dest", "// Thing is a thing.", "// New makes a Thing.",
		"// Inc counts.", "Count int", "t.Count++", "func (t *Thing) bump()")
	mpDont(t, "dest/thing.go", dest, "fixture/src")
	if _, err := os.Stat(filepath.Join(dir, "src/thing.go")); err == nil {
		t.Errorf("src/thing.go should be removed once empty")
	}
	mpWant(t, "src/use.go", mpRead(t, dir, "src/use.go"), `"fixture/dest"`, "dest.New(", "t.Count", "*dest.Thing")
	mpWant(t, "a/a.go", mpRead(t, dir, "a/a.go"), `"fixture/dest"`, "dest.New(")
	mpDont(t, "a/a.go", mpRead(t, dir, "a/a.go"), "fixture/src")
	b := mpRead(t, dir, "b/b.go")
	mpWant(t, "b/b.go", b, `"fixture/dest"`, "dest.Thing", "dest.New(")
	mpDont(t, "b/b.go", b, "fixture/src", "s.")
	c := mpRead(t, dir, "c/c.go")
	mpWant(t, "c/c.go", c, `. "fixture/src"`, `"fixture/dest"`, "dest.Thing", "dest.New(", "Local()")
	mpWant(t, "ext test", mpRead(t, dir, "src/ext_test.go"), "dest.Thing", "dest.New(", "src.Local()")
	mpWant(t, "internal test", mpRead(t, dir, "src/src_test.go"), "dest.New(")
	for _, p := range []string{"src/use.go", "a/a.go", "b/b.go", "c/c.go", "dest/thing.go"} {
		mpDont(t, p, mpRead(t, dir, p), "= dest.Thing", "type Thing =")
	}
}

func TestMovePackageDryRunChangesNothingAndHistoryRecordsMove(t *testing.T) {
	dir := mpFixture(t, mpThingFiles)
	before := mpSnapshot(t, dir)
	out, err := mpMove(t, dir, "src", "dest", "Thing", "New", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	mpWant(t, "dry-run", out, "[dry-run]", "Moves (", "Exported (1)", "Thing.count -> Thing.Count", "Files:", "references rewritten")
	mpUnchanged(t, dir, before)

	if _, err := mpMove(t, dir, "src", "dest", "Thing", "New"); err != nil {
		t.Fatal(err)
	}
	journal, err := filepath.Glob(filepath.Join(dir, ".gorefactor", "*"))
	if err != nil || len(journal) == 0 {
		t.Fatalf("no journal written (%v)", err)
	}
	found := false
	for _, j := range journal {
		if info, _ := os.Stat(j); info != nil && !info.IsDir() && strings.Contains(mpRead(t, dir, mpRel(dir, j)), "move-package") {
			found = true
		}
	}
	if !found {
		t.Errorf("journal does not record move-package: %v", journal)
	}
}

func TestMovePackageNamesFromFileAndNoExport(t *testing.T) {
	dir := mpFixture(t, mpThingFiles)
	before := mpSnapshot(t, dir)
	names := filepath.Join(dir, "names.txt")
	if err := os.WriteFile(names, []byte("# the type\nThing New\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := mpMove(t, dir, "src", "dest", "--file", names, "--no-export")
	if err == nil || !strings.Contains(err.Error(), "--no-export") || !strings.Contains(err.Error(), "Thing.count") {
		t.Fatalf("want a --no-export refusal naming Thing.count, got %v", err)
	}
	delete(before, names)
	after := mpSnapshot(t, dir)
	delete(after, names)
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s changed by a refused move", p)
		}
	}
	if _, err := mpMove(t, dir, "src", "dest", "--file", names); err != nil {
		t.Fatal(err)
	}
	mpBuilds(t, dir)
}

func TestMovePackageRefusesUnexportedNameThatStaysBehind(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go": "package src\n\nfunc Moved() int { return secret() + other() }\n",
		"src/b.go": "package src\n\nfunc secret() int { return 1 }\n\nfunc other() int { return 2 }\n",
		"x/x.go":   "package x\n\nimport \"fixture/src\"\n\nvar _ = src.Moved\n",
	})
	before := mpSnapshot(t, dir)
	_, err := mpMove(t, dir, "src", "dest", "Moved")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	mpWant(t, "error", err.Error(), "secret", "other", "src/b.go:3:6", "src/a.go:3:")
	mpUnchanged(t, dir, before)
	if _, statErr := os.Stat(filepath.Join(dir, "dest")); statErr == nil {
		t.Errorf("dest directory created by a refused move")
	}
}

func TestMovePackageRefusesImportCycle(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go":    "package src\n\nfunc Stay() int { return Moved() }\n\nfunc Moved() int { return Stay2() }\n\nfunc Stay2() int { return 1 }\n",
		"dest/d.go":   "package dest\n\nimport \"fixture/src\"\n\nfunc D() int { return src.Stay2() }\n",
		"dest/doc.go": "package dest\n",
	})
	before := mpSnapshot(t, dir)
	_, err := mpMove(t, dir, "src", "dest", "Moved")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	mpWant(t, "error", err.Error(), "import cycle", "fixture/src", "fixture/dest", " -> ")
	mpUnchanged(t, dir, before)
}

func TestMovePackageRefusesSeparatingMethodFromType(t *testing.T) {
	dir := mpFixture(t, mpThingFiles)
	before := mpSnapshot(t, dir)
	_, err := mpMove(t, dir, "src", "dest", "Thing.Total")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	mpWant(t, "error", err.Error(), "Thing.Total", "separated from its receiver type Thing")
	mpUnchanged(t, dir, before)
}

func TestMovePackageRefusesNameCollision(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go":    "package src\n\nfunc Helper() int { return 1 }\n",
		"dest/dst.go": "package dest\n\nfunc Helper() int { return 2 }\n",
	})
	before := mpSnapshot(t, dir)
	_, err := mpMove(t, dir, "src", "dest", "Helper")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	mpWant(t, "error", err.Error(), "name collision", "Helper", "dst.go")
	mpUnchanged(t, dir, before)
}

func TestMovePackageRefusesUnknownName(t *testing.T) {
	dir := mpFixture(t, map[string]string{"src/a.go": "package src\n\nfunc Helper() int { return 1 }\n"})
	_, err := mpMove(t, dir, "src", "dest", "Helpr")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want not found, got %v", err)
	}
}

func TestMovePackageRefusesConstGroupSplit(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go": "package src\n\nconst (\n\tA = iota\n\tB\n\tC\n)\n",
	})
	_, err := mpMove(t, dir, "src", "dest", "B")
	if err == nil || !strings.Contains(err.Error(), "depend on each other") {
		t.Fatalf("want a const-group refusal, got %v", err)
	}
}

func TestMovePackageBuildConstraintCarriesOver(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/plat.go": "//go:build !nevertag\n\npackage src\n\n// Plat is platform code.\nfunc Plat() string { return \"p\" }\n",
		"src/use.go":  "package src\n\nfunc Use() string { return Plat() }\n",
	})
	if _, err := mpMove(t, dir, "src", "dest", "Plat"); err != nil {
		t.Fatal(err)
	}
	mpBuilds(t, dir)
	mpWant(t, "dest/plat.go", mpRead(t, dir, "dest/plat.go"), "//go:build !nevertag", "package dest", "// Plat is platform code.")
	mpWant(t, "src/use.go", mpRead(t, dir, "src/use.go"), "dest.Plat()")
}

func TestMovePackageGenerics(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/g.go": `package src

// Stack is generic.
type Stack[T any] struct{ items []T }

// Push adds.
func (s *Stack[T]) Push(v T) { s.items = append(s.items, v) }

// Len is the size.
func (s *Stack[T]) Len() int { return len(s.items) }

// Map applies f.
func Map[T, U any](in []T, f func(T) U) []U {
	var out []U
	for _, v := range in {
		out = append(out, f(v))
	}
	return out
}
`,
		"src/h.go": "package src\n\nfunc Count() int {\n\tvar s Stack[int]\n\ts.Push(1)\n\treturn s.Len() + len(Map([]int{1}, func(i int) int { return i }))\n}\n",
		"u/u.go":   "package u\n\nimport \"fixture/src\"\n\nfunc U() int {\n\ts := &src.Stack[string]{}\n\ts.Push(\"a\")\n\treturn s.Len() + len(src.Map[string, int](nil, nil))\n}\n",
	})
	if _, err := mpMove(t, dir, "src", "stack", "Stack", "Map"); err != nil {
		t.Fatal(err)
	}
	mpBuilds(t, dir)
	mpWant(t, "stack/g.go", mpRead(t, dir, "stack/g.go"), "package stack", "type Stack[T any]", "func (s *Stack[T]) Push", "func Map[T, U any]")
	mpWant(t, "u/u.go", mpRead(t, dir, "u/u.go"), "stack.Stack[string]", "stack.Map[string, int]")
}

func TestMovePackageMovedCodeUsesStayingExportedNames(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go": "package src\n\n// Base stays.\ntype Base struct{ ID int }\n\n// NewBase stays.\nfunc NewBase() Base { return Base{ID: 1} }\n",
		"src/m.go": "package src\n\n// Wrap moves and uses Base.\nfunc Wrap() Base { return NewBase() }\n",
		"x/x.go":   "package x\n\nimport \"fixture/src\"\n\nfunc X() int { return src.Wrap().ID }\n",
	})
	if _, err := mpMove(t, dir, "src", "dest", "Wrap"); err != nil {
		t.Fatal(err)
	}
	mpBuilds(t, dir)
	mpWant(t, "dest/m.go", mpRead(t, dir, "dest/m.go"), `"fixture/src"`, "src.Base", "src.NewBase()")
	mpWant(t, "x/x.go", mpRead(t, dir, "x/x.go"), "dest.Wrap()")
}

func TestMovePackageDestinationReferencesLoseTheQualifier(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go":       "package src\n\nfunc Moved() int { return 1 }\n",
		"dest/d.go":      "package dest\n\nimport \"fixture/src\"\n\nfunc D() int { return src.Moved() }\n",
		"dest/e.go":      "package dest\n\nfunc E() int { return 2 }\n",
		"dest/e_test.go": "package dest\n\nimport \"testing\"\n\nfunc TestE(t *testing.T) { _ = E() }\n",
	})
	if _, err := mpMove(t, dir, "src", "dest", "Moved", "--to-file", "e.go"); err != nil {
		t.Fatal(err)
	}
	mpBuilds(t, dir)
	d := mpRead(t, dir, "dest/d.go")
	mpWant(t, "dest/d.go", d, "return Moved()")
	mpDont(t, "dest/d.go", d, "fixture/src")
	mpWant(t, "dest/e.go", mpRead(t, dir, "dest/e.go"), "func Moved()", "func E()")
}

func TestMovePackageMovedTestHelperAndExternalTestPackage(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go":      "package src\n\nfunc A() int { return 1 }\n",
		"src/a_test.go": "package src\n\nimport \"testing\"\n\n// fixtureValue is a test helper.\nfunc fixtureValue() int { return 1 }\n\nfunc TestA(t *testing.T) {\n\tif A() != fixtureValue() {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	// A test-file declaration used from a test that stays is refused: it
	// would become unexported-and-unimportable.
	_, err := mpMove(t, dir, "src", "dest", "fixtureValue")
	if err == nil || !strings.Contains(err.Error(), "test file") {
		t.Fatalf("want a test-file refusal, got %v", err)
	}
}

func TestMovePackageNewDestWithDifferingPackageName(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a.go": "package src\n\nfunc Moved() int { return 1 }\n",
		"x/x.go":   "package x\n\nimport \"fixture/src\"\n\nvar _ = src.Moved()\n",
	})
	if _, err := mpMove(t, dir, "src", "my-worker", "Moved", "--package", "foo"); err != nil {
		t.Fatal(err)
	}
	mpBuilds(t, dir)
	mpWant(t, "x/x.go", mpRead(t, dir, "x/x.go"), "\"fixture/my-worker\"", "foo.Moved()")
}

func TestMovePackageRefusesToFileInExternalTestPackage(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/a_test.go":      "package src\n\nfunc Moved() int { return 1 }\n",
		"dest/d.go":          "package dest\n",
		"dest/d_ext_test.go": "package dest_test\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n",
	})
	before := mpSnapshot(t, dir)
	_, err := mpMove(t, dir, "src", "dest", "Moved", "--to-file", "d_ext_test.go")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	mpWant(t, "error", err.Error(), "d_ext_test.go", "another package")
	mpUnchanged(t, dir, before)
}

func TestMovePackageMovedCodeDeclaresOwnUnexportedMembers(t *testing.T) {
	dir := mpFixture(t, map[string]string{
		"src/s.go": `package src

type Box struct {
	inner struct{ name string }
}

func (b *Box) Name() string { return b.inner.name }

type Namer interface{ label() string }

func Local() string {
	v := struct{ name string }{name: "x"}
	var n interface{ hidden() }
	_ = n
	return v.name
}

const X = 1 // note

type T int // tnote
`,
		"use/use.go": `package use

import "fixture/src"

var _ = src.X
`,
	})
	if out, err := mpMove(t, dir, "src", "dest", "Box", "Namer", "Local", "X", "T"); err != nil {
		t.Fatalf("move refused: %v\n%s", err, out)
	}
	dest := mpRead(t, dir, "dest/s.go")
	mpWant(t, "dest/s.go", dest, "const X = 1 // note", "type T int // tnote")
	if _, err := os.Stat(filepath.Join(dir, "src/s.go")); err == nil {
		mpDont(t, "src/s.go", mpRead(t, dir, "src/s.go"), "// note", "// tnote")
	}
	mpBuilds(t, dir)
}
