package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var splitMapFixture = map[string]string{
	"go.mod": "module fixture\n\ngo 1.21\n",
	"p/a.go": `package p

func RunA() {
	helper()
	var w Worker = newImpl()
	w.Run()
	onlyA()
}
`,
	"p/b.go": `package p

func RunB() {
	helper()
	onlyB()
	_ = limit
}

const limit = 3
`,
	"p/shared.go": `package p

type Worker interface {
	Run()
}

type impl struct{ n int }

func newImpl() *impl { return &impl{} }

func (i *impl) Run() { deep() }

func (i *impl) Unused() {}

func deep() {}

func helper() {}

func orphan() {}
`,
	"p/mixed.go": `package p

func onlyA() {
	a1()
	a2()
}

func a1() {}

func a2() {}

func onlyB() {
	println("b")
}
`,
}

func TestSplitMapCategories(t *testing.T) {
	res := splitMapFixtureResult(t)
	got := map[string]string{}
	for _, d := range res.Decls {
		got[d.Name] = d.Category
	}
	want := map[string]string{
		"RunA":        "RunA",
		"RunB":        "RunB",
		"onlyA":       "RunA",
		"a1":          "RunA",
		"a2":          "RunA",
		"onlyB":       "RunB",
		"limit":       "RunB",
		"helper":      "RunA+RunB",
		"Worker":      "RunA",
		"newImpl":     "RunA",
		"impl":        "RunA",
		"impl.Run":    "RunA", // only called through the Worker interface
		"deep":        "RunA", // reached through impl.Run
		"impl.Unused": "none", // not an interface method, so not pulled in
		"orphan":      "none",
	}
	for name, cat := range want {
		if got[name] != cat {
			t.Errorf("%s: category %q, want %q", name, got[name], cat)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d declarations, want %d: %v", len(got), len(want), got)
	}
}

func TestSplitMapText(t *testing.T) {
	var buf bytes.Buffer
	writeSplitMapText(&buf, splitMapFixtureResult(t))
	out := buf.String()
	for _, want := range []string{
		"Categories:",
		"RunA+RunB: 1 declarations",
		"none: 2 declarations",
		"mixed.go:",
		"Files at least 90% one category:",
		"a.go: RunA (100%)",
		"Mixed files (largest first), minority declarations:",
		"func onlyB (3 lines) — RunB",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "mixed.go: 9 lines, mostly RunA") == false {
		t.Errorf("mixed.go should be listed as mixed, mostly RunA:\n%s", out)
	}
}

func TestSplitMapJSON(t *testing.T) {
	dir := writeSplitMapFixture(t)
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := splitMapCommand([]string{dir, "--root", "RunA", "--root=RunB", "--json"})
	w.Close()
	os.Stdout = old
	if err != nil {
		t.Fatal(err)
	}
	var res splitMapResult
	if err := json.NewDecoder(r).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if len(res.Roots) != 2 || len(res.Decls) != 15 {
		t.Fatalf("roots=%v decls=%d", res.Roots, len(res.Decls))
	}
	for _, d := range res.Decls {
		if d.Name == "impl.Run" && (d.File != "shared.go" || d.Kind != "method" || d.Lines != 1 || d.Category != "RunA") {
			t.Errorf("impl.Run = %+v", d)
		}
	}
}

func TestSplitMapUnknownRoot(t *testing.T) {
	g, err := loadSplitMapGraph(writeSplitMapFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := computeSplitMap(g, []string{"Nope"}); err == nil {
		t.Fatal("expected error for unknown root")
	}
}

func TestSplitMapRequiresRoot(t *testing.T) {
	if err := splitMapCommand([]string{"."}); err == nil {
		t.Fatal("expected usage error without --root")
	}
}

func TestSplitRootsDedupes(t *testing.T) {
	roots, rest, err := splitRoots([]string{"dir", "--root", "A", "--root=A", "--root", "T:M", "--root", "T.M"})
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 2 || roots[0] != "A" || roots[1] != "T:M" {
		t.Fatalf("roots = %v", roots)
	}
	if len(rest) != 1 || rest[0] != "dir" {
		t.Fatalf("rest = %v", rest)
	}
}

func TestSplitRootsRejectsMissingValue(t *testing.T) {
	for _, args := range [][]string{
		{"dir", "--root", "--json"},
		{"dir", "--root"},
		{"dir", "--root="},
	} {
		if _, _, err := splitRoots(args); err == nil {
			t.Errorf("splitRoots(%v): expected usage error", args)
		}
	}
}

func writeSplitMapFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range splitMapFixture {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "p")
}

func splitMapFixtureResult(t *testing.T) *splitMapResult {
	t.Helper()
	g, err := loadSplitMapGraph(writeSplitMapFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	res, err := computeSplitMap(g, []string{"RunA", "RunB"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}
