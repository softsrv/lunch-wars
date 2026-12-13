// Package pins holds tests that fail when a toolchain or tool pin starts to float.
// They read the pin-bearing files with plain line scans and add no dependency.
package pins

import (
	"os"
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
		if exportIdx < 0 && strings.HasPrefix(l, "export GOTOOLCHAIN") &&
			strings.Contains(l, "go.mod") && strings.Contains(l, "toolchain") {
			exportIdx = i
		}
		if guardIdx < 0 && strings.HasPrefix(l, "$(error") && strings.Contains(l, "toolchain") {
			guardIdx = i
		}
	}
	if exportIdx < 0 {
		t.Fatal("Makefile must `export GOTOOLCHAIN` derived from go.mod's toolchain line")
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
