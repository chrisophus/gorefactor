package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mpFixture writes a fixture module and returns its directory.
func mpFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module fixture\n\ngo 1.21\n"
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// mpMove runs move-package inside the fixture and returns what it printed.
func mpMove(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(old) }()
	oldOut := os.Stdout
	rd, wr, _ := os.Pipe()
	os.Stdout = wr
	err := movePackageCommand(args)
	wr.Close()
	os.Stdout = oldOut
	out, _ := io.ReadAll(rd)
	return string(out), err
}

// mpBuilds asserts the fixture builds and go vet is clean, tests included.
func mpBuilds(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

func mpRead(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func mpWant(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("%s missing %q:\n%s", what, w, text)
		}
	}
}

func mpDont(t *testing.T, what, text string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(text, b) {
			t.Errorf("%s should not contain %q:\n%s", what, b, text)
		}
	}
}

// mpSnapshot reads every file of dir.
func mpSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.Contains(p, ".gorefactor") {
			b, _ := os.ReadFile(p)
			snap[p] = string(b)
		}
		return nil
	})
	return snap
}

func mpUnchanged(t *testing.T, dir string, before map[string]string) {
	t.Helper()
	after := mpSnapshot(t, dir)
	if len(after) != len(before) {
		t.Errorf("file set changed: %d files before, %d after", len(before), len(after))
	}
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s changed by a refused move", p)
		}
	}
}

func mpRel(dir, p string) string {
	rel, _ := filepath.Rel(dir, p)
	return rel
}

// mpTests asserts the fixture's own tests pass.
func mpTests(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("go", "test", "./...")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test failed after the move: %v\n%s", err, out)
	}
}
