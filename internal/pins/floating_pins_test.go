package pins

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Claim 1.4: no pin in go.mod, Makefile, Dockerfile or compose.yaml floats.
// The line scan fails closed: it reads EVERY line of those four files as raw
// text and refuses any floating marker anywhere on it. The only lines skipped
// are full-line `#` comments that do not continue a line ending in `\` (in
// go.mod, none: `#` is not its comment). compose.yaml is also decoded with a
// YAML parser, so which key is an image is decided by structure, never by
// indentation. Prose files (README.md, CONTRIBUTING.md) are not read, so
// they may name the forbidden forms.

var (
	fltImageTagRe  = regexp.MustCompile(`^\d+(\.\d+)+(-[A-Za-z0-9.]+)?$`)
	fltDigestRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	fltGoInstallRe = regexp.MustCompile(`\bgo\s+(install|get)\b`)
	fltShellSepRe  = regexp.MustCompile(`&&|\|\||[;|]`)
	fltLatestRe    = regexp.MustCompile(`(?i)[@:]latest\b`)
	// A module path with a version: `example.com/x/y@<version>`.
	fltModVersionRe = regexp.MustCompile(`((?:[A-Za-z0-9._~-]+/)+[A-Za-z0-9._~-]+)@([^\s"';)&|]+)`)
	fltDockerFromRe = regexp.MustCompile(`(?i)\bfrom=([^\s,]+)`)
	fltDigitsRe     = regexp.MustCompile(`^\d+$`)
)

// fltScanLines returns every line of a pin file to scan. With hashComments, a
// line whose first non-blank character is `#` is skipped, unless the line
// before it ends in `\` (then it may be part of a command, so it is scanned).
func fltScanLines(text string, hashComments bool) []string {
	var out []string
	prevContinues := false
	for _, l := range lines(text) {
		continues := strings.HasSuffix(strings.TrimRight(l, " \t\r"), "\\")
		comment := hashComments && strings.HasPrefix(strings.TrimSpace(l), "#")
		if !comment || prevContinues {
			out = append(out, l)
		}
		prevContinues = continues
	}
	return out
}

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

// fltLineProblems applies the markers every pin file shares to one raw line:
// `@latest` / `:latest` anywhere, any `module/path@version` whose version is
// not an exact vX.Y.Z, and any `go install` / `go get` (in any command of a
// `&&`, `||`, `;` or `|` chain, wherever it sits on the line) of a package
// without an exact @vX.Y.Z.
func fltLineProblems(l string) []string {
	var problems []string
	line := strings.TrimSpace(l)
	if fltLatestRe.MatchString(l) {
		problems = append(problems, "floating latest: "+line)
	}
	for _, m := range fltModVersionRe.FindAllStringSubmatch(l, -1) {
		if !semverRe.MatchString(m[2]) {
			problems = append(problems, "module version is not an exact vX.Y.Z: "+m[0])
		}
	}
	for _, cmd := range fltShellSepRe.Split(l, -1) {
		loc := fltGoInstallRe.FindStringIndex(cmd)
		if loc == nil {
			continue
		}
		pkgs := 0
		for _, arg := range strings.Fields(cmd[loc[1]:]) {
			arg = strings.Trim(arg, `"'()`)
			if arg == "" || strings.HasPrefix(arg, "-") {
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
	return problems
}

func fltAllLineProblems(text string, hashComments bool) []string {
	var problems []string
	for _, l := range fltScanLines(text, hashComments) {
		problems = append(problems, fltLineProblems(l)...)
	}
	return problems
}

// fltGoModProblems checks go.mod's toolchain line and air require, and every
// line for the shared markers.
func fltGoModProblems(gomod string) []string {
	problems := fltAllLineProblems(gomod, false)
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

// fltMakefileProblems scans every Makefile line (recipe, rule, assignment or
// anything else) for the shared markers.
func fltMakefileProblems(mk string) []string {
	return fltAllLineProblems(mk, true)
}

// fltDockerfileProblems scans every Dockerfile line for the shared markers,
// checks every FROM instruction's image (a FROM whose image is on a
// continuation line fails: its reference reads as `\`), and every `from=`
// (COPY --from, RUN --mount from=) names an earlier stage, a stage index or a
// pinned image.
func fltDockerfileProblems(df string) []string {
	var problems []string
	stages := map[string]bool{}
	for _, l := range fltScanLines(df, true) {
		problems = append(problems, fltLineProblems(l)...)
		fields := strings.Fields(l)
		if len(fields) > 0 && strings.EqualFold(fields[0], "FROM") {
			var ref string
			rest := fields[1:]
			for i, f := range rest {
				if !strings.HasPrefix(f, "--") {
					ref = f
					if i+2 < len(rest) && strings.EqualFold(rest[i+1], "AS") {
						stages[strings.ToLower(rest[i+2])] = true
					}
					break
				}
			}
			if p := fltImageRefProblem(ref); p != "" {
				problems = append(problems, "FROM "+p)
			}
			continue
		}
		for _, m := range fltDockerFromRe.FindAllStringSubmatch(l, -1) {
			v := strings.Trim(m[1], `"'`)
			if stages[strings.ToLower(v)] || fltDigitsRe.MatchString(v) {
				continue
			}
			if p := fltImageRefProblem(v); p != "" {
				problems = append(problems, "from= "+p)
			}
		}
	}
	return problems
}

// fltComposeProblems scans every compose.yaml line for the shared markers
// (`@latest` / `:latest` anywhere, comments aside), then decodes the file with
// the shared YAML walker (composeImageKeys): every `image` key at any depth,
// block or flow style, must be a scalar in any quoting style naming an exact
// tag plus a sha256 digest. A non-scalar value, an alias, a merge key, an
// invalid file or more than one document is a problem. A file with no YAML
// document (comments only) names no image.
func fltComposeProblems(compose string) []string {
	problems := fltAllLineProblems(compose, true)
	_, keys, walkProblems := composeImageKeys(compose)
	problems = append(problems, walkProblems...)
	for _, k := range keys {
		at := strings.Join(k.path, ".")
		if k.value.Kind != yaml.ScalarNode {
			problems = append(problems, at+": image is not a scalar")
			continue
		}
		if p := fltImageRefProblem(k.value.Value); p != "" {
			problems = append(problems, at+": "+p)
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
		{"make inline rule recipe latest", fltMakefileProblems("tool: ; go install example.com/tool@latest\n"), true},
		{"make inline rule recipe unversioned", fltMakefileProblems("tool: ; go install example.com/tool\n"), true},
		{"make inline rule recipe exact", fltMakefileProblems("tool: ; go install example.com/tool@v1.2.3\n"), false},
		{"make space-indented recipe latest", fltMakefileProblems(".RECIPEPREFIX = >\nx:\n> go install example.com/t@latest\n"), true},
		{"make variable holds latest", fltMakefileProblems("AIR := github.com/air-verse/air@latest\nx:\n\tgo run $(AIR)\n"), true},
		{"make go run module latest", fltMakefileProblems("x:\n\tgo run example.com/t@latest\n"), true},
		{"make go run module branch", fltMakefileProblems("x:\n\tgo run example.com/t@main\n"), true},
		{"make shell call latest", fltMakefileProblems("V := $(shell go install example.com/t@latest)\n"), true},
		{"make continuation latest", fltMakefileProblems("x:\n\tgo build ./... && \\\n\tgo install example.com/t@latest\n"), true},
		{"make comment after continuation scanned", fltMakefileProblems("x:\n\techo a \\\n# go install example.com/t@latest\n"), true},
		{"make docker latest", fltMakefileProblems("x:\n\tdocker run redis:latest\n"), true},
		{"make upper LATEST", fltMakefileProblems("x:\n\tgo install example.com/t@LATEST\n"), true},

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
		{"FROM image on continuation line", fltDockerfileProblems("FROM \\\n  golang:latest\n"), true},
		{"COPY --from floating image", fltDockerfileProblems("FROM golang:1.27.5-bookworm" + fltDigest + "\nCOPY --from=redis:latest /x /x\n"), true},
		{"COPY --from unpinned image", fltDockerfileProblems("FROM golang:1.27.5-bookworm" + fltDigest + "\nCOPY --from=alpine /x /x\n"), true},
		{"COPY --from named stage", fltDockerfileProblems("FROM golang:1.27.5-bookworm" + fltDigest + " AS build\nFROM golang:1.27.5-bookworm" + fltDigest + "\nCOPY --from=build /x /x\n"), false},
		{"RUN go install latest", fltDockerfileProblems("FROM golang:1.27.5-bookworm" + fltDigest + "\nRUN go install example.com/t@latest\n"), true},
		{"RUN after && go install unversioned", fltDockerfileProblems("FROM golang:1.27.5-bookworm" + fltDigest + "\nRUN true && go install example.com/t\n"), true},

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
		{"compose flow-style sidecar latest", fltComposeProblems("services:\n  cache: {image: redis:latest}\n"), true},
		{"compose flow-style sidecar unpinned, no latest", fltComposeProblems("services:\n  cache: {image: redis:7}\n"), true},
		// The parser decides structure: a pinned flow-style image is a valid
		// image key with an exact ref, so the floating check passes it.
		{"compose flow-style pinned passes under the parser", fltComposeProblems("services:\n  cache: {image: \"postgres:16.16-alpine" + fltDigest + "\"}\n"), false},
		// The parser decides structure: `services: {}` names no image, so the
		// floating check has nothing that floats (composeProblems still fails it).
		{"compose empty flow services names no image", fltComposeProblems("services: {}\n"), false},
		{"compose flow sequence latest", fltComposeProblems("  cache:\n    command: [redis:latest]\n"), true},
		{"compose image on next line", fltComposeProblems("    image:\n      redis:latest\n"), true},
		{"compose image on next line unpinned, no latest", fltComposeProblems("    image:\n      redis:7.2\n"), true},
		{"compose image block scalar", fltComposeProblems("    image: >-\n      redis\n"), true},
		{"compose image literal block unpinned", fltComposeProblems("    image: |-\n      postgres:16-alpine\n"), true},
		{"compose image undefined alias", fltComposeProblems("    image: *img\n"), true},
		{"compose image defined alias", fltComposeProblems("x: &img \"postgres:16.16-alpine" + fltDigest + "\"\ny:\n  image: *img\n"), true},
		{"compose merge key", fltComposeProblems("x: &b\n  image: \"postgres:16.16-alpine" + fltDigest + "\"\ny:\n  <<: *b\n"), true},
		{"compose image not a scalar", fltComposeProblems("    image: [redis]\n"), true},
		{"compose deep image unpinned", fltComposeProblems("services:\n  a:\n    labels:\n      image: redis:7\n"), true},
		{"compose complex image key", fltComposeProblems("    ? image\n    : redis\n"), true},
		{"compose env latest", fltComposeProblems("    environment:\n      TAG: latest\n      REF: redis:latest\n"), true},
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
