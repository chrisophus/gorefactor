package orchestrator

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A method is named Type:method. Its receiver type may be exported: the guard
// against exported names is about the method (seen 2026-12-06, when
// "ReplayTicket:testsFrom" was refused as an exported symbol).
func TestRenameTyped_MethodOfExportedType(t *testing.T) {
	dir := writeRenameModule(t, map[string]string{
		"src.go": `package p

type Ticket struct{ From, fix string }

// testsFrom is where the tests come from.
func (t Ticket) testsFrom() string { return t.From + t.fix }

type other struct{}

func (other) testsFrom() string { return "other" }

func use(t Ticket) string {
	testsFrom := "local"
	return t.testsFrom() + other{}.testsFrom() + testsFrom
}
`,
		"src_test.go": `package p

import "testing"

func TestUse(t *testing.T) {
	if (Ticket{From: "a"}).testsFrom() != "a" {
		t.Fatal("testsFrom")
	}
}
`,
	})
	src := filepath.Join(dir, "src.go")
	for _, spelling := range []string{"Ticket:testsFrom", "Ticket.testsSource"} {
		newName := map[string]string{"Ticket:testsFrom": "testsSource", "Ticket.testsSource": "source"}[spelling]
		runRename(t, src, spelling, newName)
	}
	got := readSrc(t, src)
	for _, want := range []string{
		"func (t Ticket) source() string { return t.From + t.fix }",
		`func (other) testsFrom() string { return "other" }`,
		`testsFrom := "local"`,
		"return t.source() + other{}.testsFrom() + testsFrom",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if test := readSrc(t, filepath.Join(dir, "src_test.go")); !strings.Contains(test, `(Ticket{From: "a"}).source() != "a"`) {
		t.Errorf("the call in the test file was not renamed:\n%s", test)
	}
}

func TestRenameTyped_MethodRefusals(t *testing.T) {
	files := map[string]string{
		"src.go": `package p

type T struct{ taken int }

func (T) run() {}

func (T) Shown() {}

func (T) other() {}

type runner interface{ run() }

var _ runner = T{}
`,
	}
	for _, tc := range []struct{ old, new, want string }{
		{"T:run", "walk", "method T.run satisfies interface runner"},
		{"T:other", "taken", "T already has a field or method named taken"},
		{"T:other", "run", "T already has a field or method named run"},
		{"T:Shown", "hidden", "only supports unexported identifiers"},
		{"T:missing", "x", "not found"},
	} {
		dir := writeRenameModule(t, files)
		src := filepath.Join(dir, "src.go")
		before := readSrc(t, src)
		res, err := NewOrchestrator().ExecuteOperations([]*RefactoringOperation{{
			Type:       "rename_declaration",
			File:       src,
			Target:     &TargetSpecification{FunctionName: tc.old},
			Parameters: map[string]any{"newName": tc.new},
		}})
		said := fmt.Sprint(err)
		if res != nil {
			said += fmt.Sprint(res.Errors)
		}
		if (res != nil && res.Success) || !strings.Contains(said, tc.want) {
			t.Errorf("rename %s -> %s: got %s, want a refusal containing %q", tc.old, tc.new, said, tc.want)
		}
		if readSrc(t, src) != before {
			t.Errorf("rename %s -> %s changed the file although it was refused", tc.old, tc.new)
		}
	}
}
