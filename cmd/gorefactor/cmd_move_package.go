package main

import (
	"bufio"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

var movePackageFlags = mutFlagSpec(map[string]bool{
	"--file":        true,
	"--package":     true,
	"--to-file":     true,
	"--no-export":   false,
	"--with-deps":   false,
	"--keep-method": true,
})

func init() {
	registerCommand(Command{
		Name:        "move-package",
		Mutates:     true,
		Description: "Move top-level declarations to another package and fix every reference in the module",
		Usage:       "move-package <source package dir> <destination package dir> <Name>... [--file names.txt] [--package name] [--to-file f.go] [--no-export] [--with-deps] [--keep-method Type.Method[=func],...] [--dry-run] [--json] [--gate]",
		MinArgs:     2,
		MaxArgs:     -1,
		Flags:       movePackageFlags,
		Run:         movePackageCommand,
	})
}

// movePackageReport is the plan shown by --dry-run and after a move.
type movePackageReport struct {
	Source       string         `json:"source"`
	Destination  string         `json:"destination"`
	Package      string         `json:"package"`
	Moves        []movePackageM `json:"moves"`
	Exports      []mpExport     `json:"exports"`
	FilesChanged []string       `json:"filesChanged"`
	FilesCreated []string       `json:"filesCreated"`
	FilesRemoved []string       `json:"filesRemoved"`
	References   int            `json:"references"`
	// Added are the names --with-deps added to the request.
	Added []string `json:"added"`
	// Kept are the methods --keep-method left in the source package as functions.
	Kept []mpKeptOut `json:"kept"`
	// LiteralsKeyed counts struct literals that were given field names.
	LiteralsKeyed int `json:"literalsKeyed"`
}

// mpKeptOut is one method left behind as a function.
type mpKeptOut struct {
	Method   string `json:"method"`
	Function string `json:"function"`
	File     string `json:"file"`
}

type movePackageM struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to"`
}

func movePackageCommand(args []string) error {
	pos, flags := parseFlags(args, movePackageFlags)
	if len(pos) < 2 {
		return usageErrorf("usage: move-package <source package dir> <destination package dir> <Name>... [--file names.txt]")
	}
	names := append([]string{}, pos[2:]...)
	if f := flags["--file"]; f != "" {
		more, err := readNamesFile(f)
		if err != nil {
			return err
		}
		names = append(names, more...)
	}
	m := &mutation{op: "move-package", file: pos[1]}
	m.setCommonFlags(flags)
	if len(names) == 0 {
		return m.fail(usageErrorf("move-package needs at least one declaration name (arguments or --file)"))
	}
	keep, err := parseKeepMethods(flags["--keep-method"])
	if err != nil {
		return m.fail(err)
	}
	opts := mpOptions{pkgName: flags["--package"], toFile: flags["--to-file"], noExport: flags["--no-export"] != "",
		withDeps: flags["--with-deps"] != "", keep: keep}
	r, res, err := planMovePackage(pos[0], pos[1], dedupeNames(names), opts)
	if err != nil {
		return m.fail(err)
	}
	report := r.report(res)
	if m.dryRun {
		return printMovePackageDryRun(m, report)
	}
	m.files = append(sortedKeys(res.contents), res.deleted...)
	return m.run(func() (string, error) {
		if err := r.write(res); err != nil {
			return "", err
		}
		return report.text(), nil
	})
}

func printMovePackageDryRun(m *mutation, rep *movePackageReport) error {
	if m.jsonOut {
		emitEnvelope(true, "", map[string]any{"operation": "move-package", "dryRun": true, "plan": rep, "detail": rep.text()})
		return nil
	}
	fmt.Print("[dry-run] ", rep.text())
	return nil
}

func readNamesFile(path string) ([]string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, usageErrorf("cannot read --file %s: %v", path, err)
	}
	defer fh.Close()
	var names []string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		names = append(names, strings.Fields(line)...)
	}
	return names, sc.Err()
}

func dedupeNames(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func sortedKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// planMovePackage loads the module, plans the move and refuses, changing
// nothing, when it cannot be made by moving.
func planMovePackage(srcDir, destDir string, names []string, opts mpOptions) (*mpRun, *mpResult, error) {
	srcAbs, err := filepath.Abs(srcDir)
	if err != nil {
		return nil, nil, err
	}
	destAbs, err := filepath.Abs(destDir)
	if err != nil {
		return nil, nil, err
	}
	modPath, modDir, err := loadModuleRoot(srcAbs)
	if err != nil {
		return nil, nil, err
	}
	w, err := loadMoveWorld(modPath, modDir)
	if err != nil {
		return nil, nil, err
	}
	// --with-deps: plan, add what the moved code needs that would stay, and
	// plan again until nothing is missing.
	var r *mpRun
	var added []string
	for {
		if r, err = newMoveRun(w, srcAbs, destAbs, opts); err != nil {
			return nil, nil, err
		}
		if err := r.plan(names); err != nil {
			return nil, nil, err
		}
		more := r.missingDeps(names)
		if !opts.withDeps || len(more) == 0 {
			break
		}
		names = append(names, more...)
		added = append(added, more...)
	}
	sort.Strings(added)
	r.added = added
	res, err := r.build()
	if err == nil && len(r.problems) == 0 {
		err = r.checkCycle(res)
	}
	if err != nil {
		return nil, nil, err
	}
	if len(r.problems) > 0 {
		return nil, nil, usageErrorf("move-package refused, nothing changed:\n  - %s", strings.Join(r.problems, "\n  - "))
	}
	r.warnIgnored()
	r.warnRemovedFilesNamed(res)
	return r, res, nil
}

func newMoveRun(w *mpWorld, srcAbs, destAbs string, opts mpOptions) (*mpRun, error) {
	srcPath, err := w.importPathOf(srcAbs)
	if err != nil {
		return nil, err
	}
	destPath, err := w.importPathOf(destAbs)
	if err != nil {
		return nil, err
	}
	if srcPath == destPath {
		return nil, usageErrorf("source and destination are the same package")
	}
	return &mpRun{
		w: w, opts: opts, srcPath: srcPath, srcDir: srcAbs, dest: mpDest{path: destPath, dir: destAbs},
		byFile: map[*mpFile][]*mpUnit{}, moved: map[string]*mpMovedObj{}, members: map[string]map[string]bool{},
		exports: map[string]string{},
	}, nil
}

func (r *mpRun) plan(names []string) error {
	if len(r.srcFiles()) == 0 {
		return usageErrorf("no Go package found in %s", r.srcDir)
	}
	if err := r.dest.scan(r.opts.pkgName); err != nil {
		return err
	}
	r.w.pkgName[r.dest.path] = r.dest.pkg
	r.w.collectInterfaceMethodNames()
	if err := r.resolve(names); err != nil {
		return err
	}
	r.checkKeptNames()
	r.analyze()
	return nil
}

func (r *mpRun) checkCycle(res *mpResult) error {
	cycle, err := r.findCycle(res)
	if err != nil {
		return err
	}
	if cycle != nil {
		r.problem("the move would create an import cycle: %s", strings.Join(cycle, " -> "))
		r.cycleCauses()
	}
	return nil
}

// importsSource reports whether the (unloaded) file at path imports the source package.
func (r *mpRun) importsSource(path string) bool {
	af, err := goparser.ParseFile(token.NewFileSet(), path, nil, goparser.ImportsOnly)
	if err != nil {
		return false
	}
	for _, imp := range af.Imports {
		if _, ip := importSpecOf(imp); ip == r.srcPath {
			return true
		}
	}
	return false
}

// warnIgnored tells the caller about files the loader could not analyze.
func (r *mpRun) warnIgnored() {
	for _, p := range r.w.ignored {
		if filepath.Dir(p) == r.srcDir || r.importsSource(p) {
			fmt.Fprintf(os.Stderr, "warning: %s is excluded by build constraints and was not analyzed; check it for references to the moved names\n", r.w.relPath(p))
		}
	}
}

// warnRemovedFilesNamed tells the caller about a file the move empties and
// removes while a string somewhere still names it: a test that reads source
// files by name fails after the move, and nothing else would say why.
func (r *mpRun) warnRemovedFilesNamed(res *mpResult) {
	removed := map[string]bool{}
	for _, d := range res.deleted {
		removed[filepath.Base(d)] = true
	}
	if len(removed) == 0 {
		return
	}
	for _, f := range r.w.files {
		ast.Inspect(f.syn, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if removed[filepath.Base(val)] {
				fmt.Fprintf(os.Stderr, "warning: %s names %s, which the move removes (everything in it moves)\n", r.w.position(lit.Pos()), val)
			}
			return true
		})
	}
}

func (r *mpRun) report(res *mpResult) *movePackageReport {
	rep := &movePackageReport{Source: r.srcPath, Destination: r.dest.path, Package: r.dest.pkg,
		Exports: r.exportOut, References: res.refs, Added: r.added, Kept: []mpKeptOut{}, LiteralsKeyed: res.keyed}
	if rep.Added == nil {
		rep.Added = []string{}
	}
	for _, k := range r.kept {
		rep.Kept = append(rep.Kept, mpKeptOut{Method: k.name, Function: k.funcName, File: r.w.relPath(k.file.path)})
	}
	sort.Slice(rep.Kept, func(i, j int) bool { return rep.Kept[i].Method < rep.Kept[j].Method })
	for _, u := range r.units {
		rep.Moves = append(rep.Moves, movePackageM{Name: u.name, Kind: u.kind,
			From: r.w.relPath(u.file.path), To: r.w.relPath(filepath.Join(r.dest.dir, u.destFile))})
	}
	created := map[string]bool{}
	for _, c := range res.created {
		created[c] = true
		rep.FilesCreated = append(rep.FilesCreated, r.w.relPath(c))
	}
	for _, p := range sortedKeys(res.contents) {
		if !created[p] {
			rep.FilesChanged = append(rep.FilesChanged, r.w.relPath(p))
		}
	}
	for _, d := range res.deleted {
		rep.FilesRemoved = append(rep.FilesRemoved, r.w.relPath(d))
	}
	if rep.Exports == nil {
		rep.Exports = []mpExport{}
	}
	return rep
}

func (rep *movePackageReport) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "move-package: %s -> %s (package %s)\n", rep.Source, rep.Destination, rep.Package)
	fmt.Fprintf(&b, "Moves (%d):\n", len(rep.Moves))
	for _, mv := range rep.Moves {
		fmt.Fprintf(&b, "  %s %s: %s -> %s\n", mv.Kind, mv.Name, mv.From, mv.To)
	}
	if len(rep.Exports) > 0 {
		fmt.Fprintf(&b, "Exported (%d):\n", len(rep.Exports))
		for _, e := range rep.Exports {
			fmt.Fprintf(&b, "  %s %s -> %s\n", e.Kind, e.From, e.To)
		}
	}
	if len(rep.Added) > 0 {
		fmt.Fprintf(&b, "Added by --with-deps (%d): %s\n", len(rep.Added), strings.Join(rep.Added, ", "))
	}
	if len(rep.Kept) > 0 {
		fmt.Fprintf(&b, "Kept in the source package as functions (%d):\n", len(rep.Kept))
		for _, k := range rep.Kept {
			fmt.Fprintf(&b, "  method %s -> func %s (%s)\n", k.Method, k.Function, k.File)
		}
	}
	if rep.LiteralsKeyed > 0 {
		fmt.Fprintf(&b, "Struct literals given field names: %d\n", rep.LiteralsKeyed)
	}
	fmt.Fprintf(&b, "Files: %d changed, %d created, %d removed; %d references rewritten\n",
		len(rep.FilesChanged), len(rep.FilesCreated), len(rep.FilesRemoved), rep.References)
	return b.String()
}

// write puts the planned contents on disk, then re-checks that the whole
// module still type-checks; on failure the caller restores every file.
func (r *mpRun) write(res *mpResult) error {
	_, statErr := os.Stat(r.dest.dir)
	madeDir := os.IsNotExist(statErr)
	for _, p := range sortedKeys(res.contents) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, res.contents[p], 0o644); err != nil {
			return err
		}
	}
	for _, d := range res.deleted {
		if err := os.Remove(d); err != nil {
			return err
		}
	}
	if _, err := loadMoveWorld(r.w.modPath, r.w.modDir); err != nil {
		for _, c := range res.created {
			_ = os.Remove(c)
		}
		if madeDir {
			_ = os.Remove(r.dest.dir)
		}
		return gateErrorf("the module does not type-check after the move; changes rolled back: %v", err)
	}
	return nil
}
