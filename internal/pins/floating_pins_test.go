package pins

import (
	"regexp"
	"strings"
	"testing"
)

// Claim 1.4: no pin-declaring directive in go.mod, Makefile, Dockerfile or
// compose.yaml floats. Only directive-shaped lines are scanned, never prose, so
// README.md and CONTRIBUTING.md may name the forbidden forms.

var (
	fltImageTagRe   = regexp.MustCompile(`^\d+(\.\d+)+(-[A-Za-z0-9.]+)?$`)
	fltDigestRe     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	fltGoInstallRe  = regexp.MustCompile(`\bgo\s+(install|get)\b`)
	fltShellSepRe   = regexp.MustCompile(`&&|\|\||[;|]`)
	fltComposeKeyRe = regexp.MustCompile(`^\s*(?:-\s+)?(?:image|"image"|'image')\s*:(.*)$`)
)

// fltImageRefProblem returns why an image reference floats ("" when it is an
// exact tag plus a sha256 digest).
func fltImageRefProblem(ref string) string {
	ref = strings.Trim(ref, `"'`)
	name, digest, hasDigest := strings.Cut(ref, "@")
	if !hasDigest || !fltDigestRe.MatchString(digest) {
		return "no @sha256:<64 hex> digest: " + ref
	}
	i := strings.LastIndex(name, ":")
	if i < 0 || strings.Contains(name[i:], "/") {
		return "no tag: " + ref
	}
	if tag := name[i+1:]; !fltImageTagRe.MatchString(tag) {
		return "tag " + tag + " is not an exact release: " + ref
	}
	return ""
}

// fltGoModProblems checks go.mod's toolchain line and air require.
func fltGoModProblems(gomod string) []string {
	var problems []string
	found := false
	for _, l := range lines(gomod) {
		f := strings.Fields(l)
		if len(f) >= 2 && f[0] == "toolchain" {
			found = true
			if !toolchainRe.MatchString(f[1]) {
				problems = append(problems, "toolchain is not an exact goX.Y.Z: "+f[1])
			}
		}
	}
	if !found {
		problems = append(problems, "go.mod has no toolchain line")
	}
	if v := requireVersion(gomod, airModule); !semverRe.MatchString(v) {
		problems = append(problems, "air require is not an exact vX.Y.Z: "+v)
	}
	return problems
}

// fltMakefileProblems checks every package of every `go install` / `go get`
// command on a recipe line (each command of a `&&`, `||`, `;` or `|` chain)
// for an exact @vX.Y.Z.
func fltMakefileProblems(mk string) []string {
	var problems []string
	for _, l := range lines(mk) {
		if !strings.HasPrefix(l, "\t") {
			continue
		}
		for _, cmd := range fltShellSepRe.Split(l, -1) {
			loc := fltGoInstallRe.FindStringIndex(cmd)
			if loc == nil {
				continue
			}
			pkgs := 0
			for _, arg := range strings.Fields(cmd[loc[1]:]) {
				arg = strings.Trim(arg, `"'`)
				if strings.HasPrefix(arg, "-") {
					continue
				}
				pkgs++
				_, v, ok := strings.Cut(arg, "@")
				if !ok || !semverRe.MatchString(v) {
					problems = append(problems, "go install without an exact @vX.Y.Z: "+strings.TrimSpace(cmd))
				}
			}
			if pkgs == 0 {
				problems = append(problems, "go install names no package: "+strings.TrimSpace(cmd))
			}
		}
	}
	return problems
}

// fltDockerfileProblems checks every FROM instruction, in any case and with
// any whitespace around it.
func fltDockerfileProblems(df string) []string {
	var problems []string
	for _, l := range lines(df) {
		fields := strings.Fields(l)
		if len(fields) == 0 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		var ref string
		for _, f := range fields[1:] {
			if !strings.HasPrefix(f, "--") {
				ref = f
				break
			}
		}
		if p := fltImageRefProblem(ref); p != "" {
			problems = append(problems, "FROM "+p)
		}
	}
	return problems
}

// fltComposeProblems checks every `image:` key, bare or quoted.
func fltComposeProblems(compose string) []string {
	var problems []string
	for _, l := range lines(compose) {
		m := fltComposeKeyRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		rest, _, _ := strings.Cut(m[1], " #")
		if p := fltImageRefProblem(strings.TrimSpace(rest)); p != "" {
			problems = append(problems, "image: "+p)
		}
	}
	return problems
}

const (
	fltDigest = "@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f"
)

func fltExpect(t *testing.T, name string, got []string, wantProblem bool) {
	t.Helper()
	if (len(got) > 0) != wantProblem {
		t.Errorf("%s: problems=%q, want problem=%v", name, got, wantProblem)
	}
}

func TestFloatingPins_Cases(t *testing.T) {
	gm := func(tc, air string) string {
		return "go 1.27\n" + tc + "\nrequire (\n\tgithub.com/air-verse/air " + air + " // indirect\n)\n"
	}
	for _, c := range []struct {
		name string
		got  []string
		bad  bool
	}{
		{"go.mod exact", fltGoModProblems(gm("toolchain go1.27.5", "v1.67.5")), false},
		{"go.mod patchless toolchain", fltGoModProblems(gm("toolchain go1.27", "v1.67.5")), true},
		{"go.mod toolchain default", fltGoModProblems(gm("toolchain default", "v1.67.5")), true},
		{"go.mod no toolchain", fltGoModProblems(gm("", "v1.67.5")), true},
		{"go.mod air latest", fltGoModProblems(gm("toolchain go1.27.5", "latest")), true},
		{"go.mod air pseudo-version", fltGoModProblems(gm("toolchain go1.27.5", "v1.67.5-0.2025")), true},
		{"go.mod air missing", fltGoModProblems("toolchain go1.27.5\n"), true},

		{"make exact install", fltMakefileProblems("x:\n\tgo install example.com/t@v1.2.3\n"), false},
		{"make install latest", fltMakefileProblems("x:\n\tgo install example.com/t@latest\n"), true},
		{"make install unversioned", fltMakefileProblems("x:\n\t@go install example.com/t\n"), true},
		{"make get branch", fltMakefileProblems("x:\n\tgo get -tool example.com/t@master\n"), true},
		{"make chained second latest", fltMakefileProblems("x:\n\tgo install example.com/one@v1.2.3 && go install example.com/two@latest\n"), true},
		{"make semicolon second unversioned", fltMakefileProblems("x:\n\tgo install example.com/one@v1.2.3; go install example.com/two\n"), true},
		{"make chained both exact", fltMakefileProblems("x:\n\tgo install example.com/one@v1.2.3 && go install example.com/two@v0.4.0\n"), false},
		{"make two packages second latest", fltMakefileProblems("x:\n\tgo install example.com/one@v1.2.3 example.com/two@latest\n"), true},
		{"make install no package", fltMakefileProblems("x:\n\tgo install\n"), true},
		{"make comment names latest", fltMakefileProblems("# go install x@latest\nx:\n\tgo build ./...\n"), false},

		{"FROM exact", fltDockerfileProblems("FROM golang:1.27.5-bookworm" + fltDigest + "\n"), false},
		{"FROM exact with stage", fltDockerfileProblems("FROM --platform=linux/amd64 golang:1.27.5-bookworm" + fltDigest + " AS b\n"), false},
		{"FROM latest", fltDockerfileProblems("FROM golang:latest" + fltDigest + "\n"), true},
		{"FROM no digest", fltDockerfileProblems("FROM golang:1.27.5-bookworm\n"), true},
		{"FROM no tag", fltDockerfileProblems("FROM golang" + fltDigest + "\n"), true},
		{"FROM major-only tag", fltDockerfileProblems("FROM golang:1" + fltDigest + "\n"), true},
		{"FROM short digest", fltDockerfileProblems("FROM golang:1.27.5@sha256:abc\n"), true},
		{"FROM registry port, no tag", fltDockerfileProblems("FROM localhost:5000/golang" + fltDigest + "\n"), true},
		{"FROM tab latest", fltDockerfileProblems("FROM\tgolang:latest\n"), true},
		{"from lowercase latest", fltDockerfileProblems("from golang:latest\n"), true},
		{"FROM indented no digest", fltDockerfileProblems("  FROM golang:1.27.5-bookworm\n"), true},
		{"FROM tab exact", fltDockerfileProblems("FROM\tgolang:1.27.5-bookworm" + fltDigest + "\n"), false},
		{"FROM in comment", fltDockerfileProblems("# FROM golang:latest\n"), false},

		{"compose exact", fltComposeProblems("    image: postgres:16.16-alpine" + fltDigest + "\n"), false},
		{"compose latest", fltComposeProblems("    image: postgres:latest" + fltDigest + "\n"), true},
		{"compose no digest", fltComposeProblems("    image: postgres:16.16-alpine\n"), true},
		{"compose floating minor", fltComposeProblems("    image: postgres:16-alpine" + fltDigest + "\n"), true},
		{"compose quoted floating", fltComposeProblems("    image: \"postgres:latest\"\n"), true},
		{"compose quoted key latest", fltComposeProblems("    \"image\": \"postgres:latest\"\n"), true},
		{"compose single-quoted key latest", fltComposeProblems("    'image': postgres:latest\n"), true},
		{"compose quoted key exact", fltComposeProblems("    \"image\": \"postgres:16.16-alpine" + fltDigest + "\"\n"), false},
		{"compose exact with comment", fltComposeProblems("    image: postgres:16.16-alpine" + fltDigest + " # pinned\n"), false},
		{"compose list-item key latest", fltComposeProblems("  - image: postgres:latest\n"), true},
		{"compose prose names latest", fltComposeProblems("# image: postgres:latest\n"), false},
	} {
		fltExpect(t, c.name, c.got, c.bad)
	}
}

func TestPinDirectivesDoNotFloat(t *testing.T) {
	for _, c := range []struct {
		file     string
		problems func(string) []string
	}{
		{"go.mod", fltGoModProblems},
		{"Makefile", fltMakefileProblems},
		{"Dockerfile", fltDockerfileProblems},
		{"compose.yaml", fltComposeProblems},
	} {
		for _, p := range c.problems(readRepoFile(t, c.file)) {
			t.Errorf("%s: %s", c.file, p)
		}
	}
}
