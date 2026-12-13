package changectx

import (
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

const fieldsBase = `package box

// Box holds things.
type Box struct {
	Name string
	Size int
}

// Label mentions the type only.
func Label(b *Box) string { return b.Name }

// Resize reads the Size field.
func Resize(b *Box) int { return b.Size * 2 }

// Make writes the Size field by key.
func Make() Box { return Box{Size: 3} }

// Mention takes the type and ignores it.
func Mention(b Box) {}
`

const fieldsTest = `package box

import "testing"

func TestLabel(t *testing.T) { _ = Label(&Box{}) }

func TestResize(t *testing.T) { _ = Resize(&Box{Size: 1}) }
`

func TestFieldsOnlyAddedFieldExpandsNoMentions(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tSize int\n", "\tSize int\n\tColor string\n", 1)
	})
	if got := roleSymbols(env, RoleCaller); len(got) != 0 {
		t.Errorf("callers = %v, want none for an added field", got)
	}
	if got := roleSymbols(env, RoleTest); len(got) != 0 {
		t.Errorf("tests = %v, want none for an added field", got)
	}
}

func TestFieldsOnlyEditedFieldFollowsTheField(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tSize int\n", "\tSize int64 `json:\"size\"`\n", 1)
	})
	callers := roleSymbols(env, RoleCaller)
	if strings.Join(callers, ",") != "Make,Resize" {
		t.Errorf("callers = %v, want [Make Resize]", callers)
	}
	// A test that reaches the field through Resize is the second hop and
	// carries no covers; only direct coverage names the field.
	var tests []string
	for _, x := range env.Expansions {
		if x.Role == RoleTest && x.Details["covers"] != "" {
			tests = append(tests, x.Symbol)
		}
	}
	if strings.Join(tests, ",") != "TestResize" {
		t.Errorf("tests = %v, want [TestResize]", tests)
	}
	for _, x := range env.Expansions {
		if x.Role == RoleCaller || x.Role == RoleTest {
			key := "calls"
			if x.Role == RoleTest {
				key = "covers"
				if x.Details[key] == "" {
					continue
				}
			}
			if x.Details[key] != "Box.Size" {
				t.Errorf("%s %s = %q, want Box.Size", x.Symbol, key, x.Details[key])
			}
		}
	}
}

// A neighbour gofmt re-aligned is not a changed field: only the added field's
// own mentions count, and it has none.
func TestFieldsOnlyRealignedNeighbourExpandsNothing(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tName string\n\tSize int\n",
			"\tName  string\n\tSize  int\n\tColor string\n", 1)
	})
	if got := roleSymbols(env, RoleCaller); len(got) != 0 {
		t.Errorf("callers = %v, want none for a re-aligned neighbour", got)
	}
	if got := roleSymbols(env, RoleTest); len(got) != 0 {
		t.Errorf("tests = %v, want none for a re-aligned neighbour", got)
	}
}

// A neighbour whose type really changed still follows the field, even when the
// line is re-aligned at the same time.
func TestFieldsOnlyRealignedNeighbourWithNewTypeFollowsField(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tName string\n\tSize int\n",
			"\tName  string\n\tSize  int64\n\tColor string\n", 1)
	})
	callers := roleSymbols(env, RoleCaller)
	if strings.Join(callers, ",") != "Make,Resize" {
		t.Errorf("callers = %v, want [Make Resize]", callers)
	}
}

func TestFieldsOnlyRealignedNeighbourWithNewTagFollowsField(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tName string\n\tSize int\n",
			"\tName  string\n\tSize  int `json:\"size\"`\n\tColor string\n", 1)
	})
	callers := roleSymbols(env, RoleCaller)
	if strings.Join(callers, ",") != "Make,Resize" {
		t.Errorf("callers = %v, want [Make Resize]", callers)
	}
}

func TestFieldsOnlyEmbeddedFieldKeepsTypeTarget(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tSize int\n", "\tSize int\n\tstringer\n", 1) +
			"\ntype stringer interface{ String() string }\n"
	})
	callers := roleSymbols(env, RoleCaller)
	if strings.Join(callers, ",") != "Label,Make,Mention,Resize" {
		t.Errorf("callers = %v, want every function naming Box", callers)
	}
}

func TestFieldsOnlyTypeLineEditKeepsTypeTarget(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "type Box struct {", "type Box struct { // edited", 1)
	})
	callers := roleSymbols(env, RoleCaller)
	if strings.Join(callers, ",") != "Label,Make,Mention,Resize" {
		t.Errorf("callers = %v, want every function naming Box", callers)
	}
}

func TestFieldsOnlyRemovedFieldKeepsTypeTarget(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tSize int\n", "", 1)
	})
	if got := roleSymbols(env, RoleCaller); !contains(got, "Mention") {
		t.Errorf("callers = %v, want Mention (type target kept on removal)", got)
	}
}

// A field that only moved is still changed: position matters to unkeyed
// literals and conversions.
func TestFieldsOnlyReorderedFieldsStillFollowFields(t *testing.T) {
	env := fieldsEnvelope(t, func(s string) string {
		return strings.Replace(s, "\tName string\n\tSize int\n", "\tSize int\n\tName string\n", 1)
	})
	if got := roleSymbols(env, RoleCaller); len(got) == 0 {
		t.Errorf("callers = none, want the users of the moved fields")
	}
}

func contains(xs []string, s string) bool {
	return slices.Contains(xs, s)
}

// fieldsEnvelope commits fieldsBase, applies edit to box.go and builds.
func fieldsEnvelope(t *testing.T, edit func(string) string) *Envelope {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	writeFile(t, dir, "go.mod", "module example.com/box\n\ngo 1.26\n")
	writeFile(t, dir, "box.go", fieldsBase)
	writeFile(t, dir, "box_test.go", fieldsTest)
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", "box")
	writeFile(t, dir, "box.go", edit(fieldsBase))
	return buildFixture(t, dir)
}

func roleSymbols(env *Envelope, role Role) []string {
	var out []string
	for _, x := range env.Expansions {
		if x.Role == role {
			out = append(out, x.Symbol)
		}
	}
	sort.Strings(out)
	return out
}
