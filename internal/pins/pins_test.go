// Package pins holds tests that fail when a toolchain or tool pin starts to float.
// They read the pin-bearing files with plain line scans and add no dependency.
package pins

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	toolchainRe  = regexp.MustCompile(`^go\d+\.\d+\.\d+$`)
	semverRe     = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	goReleaseLit = regexp.MustCompile(`go\d+\.\d+(\.\d+)?\b`)
)

const airModule = "github.com/air-verse/air"

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func lines(s string) []string { return strings.Split(s, "\n") }

// toolchainValue returns the value of go.mod's `toolchain` directive ("" if absent).
func toolchainValue(gomod string) string {
	for _, l := range lines(gomod) {
		f := strings.Fields(l)
		if len(f) >= 2 && f[0] == "toolchain" {
			return f[1]
		}
	}
	return ""
}

// hasToolDirective reports whether go.mod has `tool <module>` (single-line or in a block).
func hasToolDirective(gomod, module string) bool {
	inBlock := false
	for _, l := range lines(gomod) {
		f := strings.Fields(l)
		switch {
		case len(f) == 2 && f[0] == "tool" && f[1] == "(":
			inBlock = true
		case inBlock && len(f) == 1 && f[0] == ")":
			inBlock = false
		case inBlock && len(f) >= 1 && f[0] == module:
			return true
		case len(f) >= 2 && f[0] == "tool" && f[1] == module:
			return true
		}
	}
	return false
}

// requireVersion returns the version go.mod requires for module ("" if none).
// A trailing comment (// indirect) is allowed.
func requireVersion(gomod, module string) string {
	inBlock := false
	for _, l := range lines(gomod) {
		f := strings.Fields(l)
		switch {
		case len(f) == 2 && f[0] == "require" && f[1] == "(":
			inBlock = true
		case inBlock && len(f) == 1 && f[0] == ")":
			inBlock = false
		case inBlock && len(f) >= 2 && f[0] == module:
			return f[1]
		case len(f) >= 3 && f[0] == "require" && f[1] == module:
			return f[2]
		}
	}
	return ""
}

func TestToolchainValue(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"exact", "go 1.27\n\ntoolchain go1.27.5\n", "go1.27.5"},
		{"absent", "go 1.27\n", ""},
		{"comment", "// toolchain go1.27.5\n", ""},
		{"trailing comment", "toolchain go1.27.5 // pinned\n", "go1.27.5"},
	}
	for _, c := range cases {
		if got := toolchainValue(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestToolchainShapeAccepts(t *testing.T) {
	for v, want := range map[string]bool{
		"go1.27.5": true, "go1.27": false, "go1.27rc1": false, "go1.27.5-rc1": false,
		"": false, "local": false, "default": false, "go1.27.x": false,
	} {
		if got := toolchainRe.MatchString(v); got != want {
			t.Errorf("toolchain %q: got %v, want %v", v, got, want)
		}
	}
}

func TestGoModToolchainIsExact(t *testing.T) {
	v := toolchainValue(readRepoFile(t, "go.mod"))
	if !toolchainRe.MatchString(v) {
		t.Fatalf("go.mod needs a `toolchain goX.Y.Z` line with a full patch version, got %q", v)
	}
}

func TestMakefileRunsGoUnderGoModToolchain(t *testing.T) {
	mk := readRepoFile(t, "Makefile")
	ls := lines(mk)

	exportIdx, guardIdx := -1, -1
	for i, l := range ls {
		if exportIdx < 0 && isOverridePin(l) {
			exportIdx = i
		}
		if guardIdx < 0 && strings.HasPrefix(l, "$(error") && strings.Contains(l, "toolchain") {
			guardIdx = i
		}
	}
	if exportIdx < 0 {
		t.Fatal("Makefile must `override export GOTOOLCHAIN :=` derived from go.mod's toolchain line")
	}
	for _, p := range gotoolchainAssignProblems(mk) {
		t.Error(p)
	}
	if guardIdx < 0 {
		t.Fatal("Makefile must $(error ...) when go.mod has no toolchain line")
	}
	// The guard must test the exported value, in an ifeq opened before the $(error).
	if guardIdx == 0 || !strings.HasPrefix(ls[guardIdx-1], "ifeq") ||
		!strings.Contains(ls[guardIdx-1], "GOTOOLCHAIN") || guardIdx < exportIdx {
		t.Fatalf("$(error) guard must follow the export inside `ifeq ($(strip $(GOTOOLCHAIN)),)`")
	}

	for i, l := range ls {
		// No second hard-coded release: a literal goX.Y[.Z] outside comments.
		code := l
		if j := strings.Index(code, "#"); j >= 0 {
			code = code[:j]
		}
		if goReleaseLit.MatchString(code) && !strings.HasPrefix(code, "$(error") &&
			!strings.Contains(code, "goX.Y.Z") {
			t.Errorf("Makefile:%d hard-codes a Go release: %q", i+1, l)
		}
		// Recipes must not call toolchain binaries directly.
		if strings.HasPrefix(l, "\t") {
			cmd := strings.TrimLeft(l, "\t @-")
			if strings.HasPrefix(cmd, "gofmt") ||
				strings.HasPrefix(cmd, "air ") {
				t.Errorf("Makefile:%d runs a toolchain binary directly: %q", i+1, l)
			}
		}
	}
}

// isOverridePin reports whether a Makefile line is the one form of the pin that
// a caller cannot replace: `override export GOTOOLCHAIN :=` read from go.mod's
// toolchain line. A plain `export GOTOOLCHAIN :=` loses to `make GOTOOLCHAIN=x`.
func isOverridePin(l string) bool {
	f := strings.Fields(l)
	return len(f) >= 4 && f[0] == "override" && f[1] == "export" &&
		f[2] == "GOTOOLCHAIN" && f[3] == ":=" &&
		strings.Contains(l, "go.mod") && strings.Contains(l, "toolchain")
}

var gotoolchainAssignRe = regexp.MustCompile(`^\s*(?:(?:override|export)\s+)*GOTOOLCHAIN\s*(?:=|:=|::=|\?=|\+=|!=)`)

// gotoolchainAssignProblems lists every Makefile (non-recipe) assignment of
// GOTOOLCHAIN that is not the single override pin, and a second pin.
func gotoolchainAssignProblems(mk string) []string {
	var out []string
	pins := 0
	for i, l := range lines(mk) {
		if strings.HasPrefix(l, "\t") || !gotoolchainAssignRe.MatchString(l) {
			continue
		}
		if isOverridePin(l) {
			if pins++; pins == 1 {
				continue
			}
		}
		out = append(out, fmt.Sprintf("Makefile:%d assigns GOTOOLCHAIN other than the one `override export GOTOOLCHAIN :=` from go.mod: %q", i+1, l))
	}
	if pins == 0 {
		out = append(out, "Makefile has no `override export GOTOOLCHAIN :=` from go.mod's toolchain line")
	}
	return out
}

func TestGotoolchainAssignProblems(t *testing.T) {
	const pin = "override export GOTOOLCHAIN := $(shell awk '/^toolchain /{print $$2}' go.mod)\n"
	cases := []struct {
		name, mk string
		ok       bool
	}{
		{"override pin", pin, true},
		{"plain export loses to callers", "export GOTOOLCHAIN := $(shell awk '/^toolchain /{print $$2}' go.mod)\n", false},
		{"override without export", "override GOTOOLCHAIN := $(shell awk '/^toolchain /{print $$2}' go.mod)\n", false},
		{"pin then conditional reassign", pin + "GOTOOLCHAIN ?= local\n", false},
		{"pin then export reassign", pin + "export GOTOOLCHAIN=local\n", false},
		{"two pins", pin + pin, false},
		{"no pin", "BINARY := x\n", false},
		{"recipe use is not an assignment", pin + "test:\n\tGOTOOLCHAIN=$(GOTOOLCHAIN) go test ./...\n", true},
	}
	for _, c := range cases {
		if got := gotoolchainAssignProblems(c.mk); (len(got) == 0) != c.ok {
			t.Errorf("%s: problems %q, want ok=%v", c.name, got, c.ok)
		}
	}
}

// runRepoMakefile copies the real Makefile beside the given go.mod in a temp dir
// and asks make for the GOTOOLCHAIN a recipe would see.
func runRepoMakefile(t *testing.T, gomod string, env []string, args ...string) (string, error) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Fatalf("make is needed to prove the Makefile pin: %v", err)
	}
	dir := t.TempDir()
	mk := readRepoFile(t, "Makefile") + "\nqb-print-gotoolchain:\n\t@echo \"$$GOTOOLCHAIN\"\n"
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(mk), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(makeBin, append([]string{"-s"}, append(args, "qb-print-gotoolchain")...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestMakefileGoModToolchainBeatsCallers(t *testing.T) {
	const gomod = "module x\n\ngo 1.27\n\ntoolchain go1.27.5\n"
	cases := []struct {
		name string
		env  []string
		args []string
	}{
		{"no caller value", nil, nil},
		{"command-line assignment", nil, []string{"GOTOOLCHAIN=local"}},
		{"environment value", []string{"GOTOOLCHAIN=go1.26.0"}, nil},
		{"environment value under make -e", []string{"GOTOOLCHAIN=local"}, []string{"-e"}},
	}
	for _, c := range cases {
		got, err := runRepoMakefile(t, gomod, c.env, c.args...)
		if err != nil || got != "go1.27.5" {
			t.Errorf("%s: recipe saw GOTOOLCHAIN %q (err %v), want go.mod's go1.27.5", c.name, got, err)
		}
	}
}

func TestMakefileStopsWithoutGoModToolchain(t *testing.T) {
	const gomod = "module x\n\ngo 1.27\n"
	cases := []struct {
		name string
		env  []string
		args []string
	}{
		{"no caller value", nil, nil},
		{"caller supplies a value on the command line", nil, []string{"GOTOOLCHAIN=go1.27.5"}},
		{"caller supplies a value under make -e", []string{"GOTOOLCHAIN=go1.27.5"}, []string{"-e"}},
	}
	for _, c := range cases {
		out, err := runRepoMakefile(t, gomod, c.env, c.args...)
		if err == nil || !strings.Contains(out, "no toolchain line") {
			t.Errorf("%s: make must stop when go.mod has no toolchain line, got err %v, output %q", c.name, err, out)
		}
	}
}

func TestMakefileFmtUsesGoFmt(t *testing.T) {
	recipe := targetRecipe(readRepoFile(t, "Makefile"), "fmt")
	if len(recipe) != 1 || !strings.HasPrefix(recipe[0], "go fmt") {
		t.Fatalf("make fmt must be a single `go fmt` recipe, got %q", recipe)
	}
}

// targetRecipe returns the trimmed recipe lines of a make target.
func targetRecipe(mk, target string) []string {
	var out []string
	in := false
	for _, l := range lines(mk) {
		switch {
		case strings.HasPrefix(l, target+":"):
			in = true
		case in && strings.HasPrefix(l, "\t"):
			out = append(out, strings.TrimLeft(l, "\t @-"))
		case in:
			return out
		}
	}
	return out
}

func TestAirIsLockedTool(t *testing.T) {
	gomod := readRepoFile(t, "go.mod")
	if !hasToolDirective(gomod, airModule) {
		t.Errorf("go.mod needs `tool %s`", airModule)
	}
	if got := requireVersion(gomod, airModule); got != "v1.67.5" {
		t.Errorf("go.mod must require %s at exactly v1.67.5, got %q", airModule, got)
	}
	if v := requireVersion(gomod, airModule); !semverRe.MatchString(v) {
		t.Errorf("air version %q is not an exact semver", v)
	}

	sum := readRepoFile(t, "go.sum")
	for _, version := range []string{"v1.67.5", "v1.67.5/go.mod"} {
		if !hasSumEntry(sum, airModule, version) {
			t.Errorf("go.sum lacks the h1 hash of %s %s", airModule, version)
		}
	}

	mk := readRepoFile(t, "Makefile")
	dev := targetRecipe(mk, "dev")
	if len(dev) != 1 || !strings.HasPrefix(dev[0], "go tool air") {
		t.Errorf("make dev must run `go tool air`, got %q", dev)
	}
	for i, l := range lines(mk) {
		if strings.Contains(l, "air-install") {
			t.Errorf("Makefile:%d still mentions air-install", i+1)
		}
	}
}

// hasSumEntry reports whether go.sum holds an h1 hash for exactly module at
// version, where version is either a bare version (the module archive) or
// "<version>/go.mod" (the go.mod file alone). Fields are compared whole so a
// /go.mod entry never stands in for the archive entry.
func hasSumEntry(sum, module, version string) bool {
	for _, l := range lines(sum) {
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == module && f[1] == version && strings.HasPrefix(f[2], "h1:") {
			return true
		}
	}
	return false
}

func TestHasSumEntry(t *testing.T) {
	const archive = airModule + " v1.67.5 h1:abc=\n"
	const gomodOnly = airModule + " v1.67.5/go.mod h1:def=\n"
	cases := []struct {
		name, sum, version string
		want               bool
	}{
		{"archive present", archive + gomodOnly, "v1.67.5", true},
		{"go.mod present", archive + gomodOnly, "v1.67.5/go.mod", true},
		{"only go.mod hash does not count as archive", gomodOnly, "v1.67.5", false},
		{"only archive hash does not count as go.mod", archive, "v1.67.5/go.mod", false},
		{"other version", airModule + " v1.67.4 h1:abc=\n", "v1.67.5", false},
		{"prefix module", airModule + "x v1.67.5 h1:abc=\n", "v1.67.5", false},
		{"non-h1 hash", airModule + " v1.67.5 h2:abc=\n", "v1.67.5", false},
		{"empty", "", "v1.67.5", false},
	}
	for _, c := range cases {
		if got := hasSumEntry(c.sum, airModule, c.version); got != c.want {
			t.Errorf("%s: hasSumEntry(%q) = %v, want %v", c.name, c.version, got, c.want)
		}
	}
}

func TestRequireVersionHelpers(t *testing.T) {
	gomod := "require (\n\tgithub.com/air-verse/air v1.67.5 // indirect\n)\nrequire a/b v1.0.0\ntool (\n\tgithub.com/air-verse/air\n)\n"
	if got := requireVersion(gomod, airModule); got != "v1.67.5" {
		t.Errorf("block require with comment: got %q", got)
	}
	if got := requireVersion(gomod, "a/b"); got != "v1.0.0" {
		t.Errorf("single-line require: got %q", got)
	}
	if got := requireVersion(gomod, "x/y"); got != "" {
		t.Errorf("absent require: got %q", got)
	}
	if !hasToolDirective(gomod, airModule) || hasToolDirective(gomod, "x/y") {
		t.Error("tool block detection wrong")
	}
	if !hasToolDirective("tool "+airModule+"\n", airModule) {
		t.Error("single-line tool detection wrong")
	}
}
