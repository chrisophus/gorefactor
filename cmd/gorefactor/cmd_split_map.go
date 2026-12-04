package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

func init() {
	registerCommand(Command{
		Name:        "split-map",
		ReadOnly:    true,
		Description: "Map one package for a split: what each --root reaches, per declaration and per file",
		Usage:       "split-map <package dir> --root <func> [--root <func> ...] [--json]",
		MinArgs:     1,
		MaxArgs:     1,
		Flags:       map[string]bool{"--root": true, "--json": false},
		Run:         splitMapCommand,
	})
}

// splitDeclOut is one declaration in the --json output.
type splitDeclOut struct {
	Name      string   `json:"name"`
	File      string   `json:"file"`
	Kind      string   `json:"kind"`
	Lines     int      `json:"lines"`
	Category  string   `json:"category"`
	ReachedBy []string `json:"reached_by"`
}

// splitMapResult is the computed map; both output formats render it.
type splitMapResult struct {
	Package string         `json:"package"`
	Roots   []string       `json:"roots"`
	Decls   []splitDeclOut `json:"declarations"`
}

// splitRoots extracts every --root value (the flag repeats, which the shared
// flag parser does not support) and the remaining positional arguments.
func splitRoots(args []string) (roots, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--root":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
				return nil, nil, usageErrorf("--root needs a declaration name")
			}
			roots = append(roots, args[i+1])
			i++
		case strings.HasPrefix(a, "--root="):
			v := strings.TrimPrefix(a, "--root=")
			if v == "" {
				return nil, nil, usageErrorf("--root needs a declaration name")
			}
			roots = append(roots, v)
		default:
			rest = append(rest, a)
		}
	}
	return dedupeRoots(roots), rest, nil
}

// dedupeRoots drops repeated roots, treating T:M and T.M as the same root.
func dedupeRoots(roots []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range roots {
		key := strings.Replace(r, ":", ".", 1)
		if !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	return out
}

func splitMapCommand(args []string) error {
	roots, rest, err := splitRoots(args)
	if err != nil {
		return err
	}
	pos, flags := parseFlags(rest, map[string]bool{"--json": false})
	if len(pos) != 1 || len(roots) == 0 {
		return usageErrorf("usage: split-map <package dir> --root <func> [--root <func> ...] [--json]")
	}
	g, err := loadSplitMapGraph(pos[0])
	if err != nil {
		return err
	}
	res, err := computeSplitMap(g, roots)
	if err != nil {
		return err
	}
	if flags["--json"] == "true" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	writeSplitMapText(os.Stdout, res)
	return nil
}

// computeSplitMap resolves the roots, walks reachability from each and
// assigns every declaration its category.
func computeSplitMap(g *smGraph, roots []string) (*splitMapResult, error) {
	reached := make([]map[int]bool, len(roots))
	for r, name := range roots {
		starts := g.find(strings.Replace(name, ":", ".", 1))
		if len(starts) == 0 {
			return nil, notFoundError("root declaration not found", name, g.names())
		}
		reached[r] = g.reach(starts)
	}
	res := &splitMapResult{Package: g.PkgName, Roots: roots}
	for i, d := range g.Decls {
		var by []string
		for r, name := range roots {
			if reached[r][i] {
				by = append(by, name)
			}
		}
		cat := "none"
		if len(by) > 0 {
			cat = strings.Join(by, "+")
		}
		res.Decls = append(res.Decls, splitDeclOut{Name: d.Name, File: d.File, Kind: d.Kind,
			Lines: d.Lines, Category: cat, ReachedBy: append([]string{}, by...)})
	}
	return res, nil
}

// splitFile aggregates the declarations of one file.
type splitFile struct {
	name  string
	total int
	byCat map[string]int
	decls []splitDeclOut
}

func (f *splitFile) dominant() (cat string, lines int) {
	for c, n := range f.byCat {
		if n > lines || (n == lines && c < cat) {
			cat, lines = c, n
		}
	}
	return cat, lines
}

func groupSplitFiles(decls []splitDeclOut) []*splitFile {
	byName := map[string]*splitFile{}
	var files []*splitFile
	for _, d := range decls {
		f := byName[d.File]
		if f == nil {
			f = &splitFile{name: d.File, byCat: map[string]int{}}
			byName[d.File] = f
			files = append(files, f)
		}
		f.total += d.Lines
		f.byCat[d.Category] += d.Lines
		f.decls = append(f.decls, d)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	return files
}

func sortedCats(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func writeSplitMapText(w io.Writer, res *splitMapResult) {
	fmt.Fprintf(w, "package %s: %d declarations, roots: %s\n", res.Package, len(res.Decls), strings.Join(res.Roots, ", "))
	writeSplitCategories(w, res)
	files := groupSplitFiles(res.Decls)
	fmt.Fprintln(w, "\nFiles (lines per category):")
	for _, f := range files {
		var parts []string
		for _, c := range sortedCats(f.byCat) {
			parts = append(parts, fmt.Sprintf("%s=%d", c, f.byCat[c]))
		}
		fmt.Fprintf(w, "  %s: %d lines — %s\n", f.name, f.total, strings.Join(parts, ", "))
	}
	var pure, mixed []*splitFile
	for _, f := range files {
		if _, n := f.dominant(); f.total > 0 && n*100 >= f.total*90 {
			pure = append(pure, f)
		} else if f.total > 0 {
			mixed = append(mixed, f)
		}
	}
	writeSplitPure(w, pure)
	writeSplitMixed(w, mixed)
}

func writeSplitCategories(w io.Writer, res *splitMapResult) {
	decls, lines := map[string]int{}, map[string]int{}
	for _, d := range res.Decls {
		decls[d.Category]++
		lines[d.Category] += d.Lines
	}
	fmt.Fprintln(w, "\nCategories:")
	for _, c := range sortedCats(lines) {
		fmt.Fprintf(w, "  %s: %d declarations, %d lines\n", c, decls[c], lines[c])
	}
}

func writeSplitPure(w io.Writer, pure []*splitFile) {
	fmt.Fprintln(w, "\nFiles at least 90% one category:")
	for _, f := range pure {
		c, n := f.dominant()
		fmt.Fprintf(w, "  %s: %s (%d%%)\n", f.name, c, n*100/f.total)
	}
}

func writeSplitMixed(w io.Writer, mixed []*splitFile) {
	sort.SliceStable(mixed, func(i, j int) bool { return mixed[i].total > mixed[j].total })
	fmt.Fprintln(w, "\nMixed files (largest first), minority declarations:")
	for _, f := range mixed {
		dom, n := f.dominant()
		fmt.Fprintf(w, "  %s: %d lines, mostly %s (%d%%)\n", f.name, f.total, dom, n*100/f.total)
		for _, d := range f.decls {
			if d.Category != dom {
				fmt.Fprintf(w, "    %s %s (%d lines) — %s\n", d.Kind, d.Name, d.Lines, d.Category)
			}
		}
	}
}
