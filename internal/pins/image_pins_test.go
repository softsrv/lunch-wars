package pins

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	imgToolchainLineRe = regexp.MustCompile(`(?m)^toolchain (go\d+\.\d+\.\d+)\s*(?://.*)?$`)
	fromLineRe         = regexp.MustCompile(`^FROM golang:(\d+\.\d+\.\d+)-bookworm@sha256:[0-9a-f]{64}$`)
	composePGRe        = regexp.MustCompile(`^postgres:16\.\d+-alpine@sha256:[0-9a-f]{64}$`)
	urlSpanRe          = regexp.MustCompile("[a-z][a-z0-9+.-]*://[^\\s\"'`]*")
	pgImageShapeRe     = regexp.MustCompile(`(^|[\s"'=/(])postgres(:|@)[A-Za-z0-9]`)
	pgDockerRunRe      = regexp.MustCompile(`docker run\b.*\bpostgres\b`)
	pgImageKeyRe       = regexp.MustCompile(`image:\s*\S*postgres`)
)

// versionCheckRun is the one RUN step that enforces claim 1.5: `test` exits
// non-zero, failing the image build, when the image's Go differs from go.mod's
// toolchain release. Only this exact line counts; a RUN that merely mentions
// the same words (an echo, a `|| true`) enforces nothing.
const versionCheckRun = `RUN test "$(go env GOVERSION)" = "$(awk '/^toolchain /{print $2}' go.mod)"`

// imgToolchainRelease returns go.mod's exact toolchain release ("go1.27.5").
func imgToolchainRelease(gomod string) (string, bool) {
	m := imgToolchainLineRe.FindStringSubmatch(gomod)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// dockerfileProblems lists every way the Dockerfile fails claim 1.5.
func dockerfileProblems(dockerfile, gomod string) []string {
	var problems []string
	release, ok := imgToolchainRelease(gomod)
	if !ok {
		return []string{"go.mod has no exact `toolchain goX.Y.Z` line"}
	}
	var from, env, copyMod, check int = -1, -1, -1, -1
	for i, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "FROM "):
			if from == -1 {
				from = i
			}
			m := fromLineRe.FindStringSubmatch(line)
			if m == nil {
				problems = append(problems, "FROM is not golang:X.Y.Z-bookworm@sha256:<digest>: "+line)
			} else if "go"+m[1] != release {
				problems = append(problems, "FROM release go"+m[1]+" differs from go.mod's "+release)
			}
		case line == "ENV GOTOOLCHAIN=local":
			env = i
		case strings.HasPrefix(line, "COPY ") && strings.Contains(line, "go.mod"):
			if copyMod == -1 {
				copyMod = i
			}
		case line == versionCheckRun:
			check = i
		}
	}
	if from == -1 {
		problems = append(problems, "no FROM line")
	}
	if env == -1 {
		problems = append(problems, "ENV GOTOOLCHAIN=local missing")
	}
	if copyMod == -1 {
		problems = append(problems, "no COPY of go.mod")
	}
	if check == -1 {
		problems = append(problems, "no RUN step comparing `go env GOVERSION` with go.mod's toolchain line")
	} else if copyMod != -1 && check < copyMod {
		problems = append(problems, "version check runs before go.mod is copied")
	}
	return problems
}

// composeProblems lists every way compose.yaml fails claim 1.6. It accepts
// one strict shape and nothing else: `services:` at column 0, `test-pg:` (bare
// or quoted) exactly one indent level under it, and `image:` exactly one
// indent level under `test-pg:`, a direct property of the service. That must
// be the only `image` token in the file (comments aside): an `image` at any
// other place or depth (under labels, another service, a top-level key) fails.
func composeProblems(compose string) []string {
	var problems []string
	var (
		inServices               bool
		servicesSeen             bool
		levelIndent              = -1 // one indent level, from the first key under services:
		inTestPG                 bool
		directImage, otherImages int
		image                    string
	)
	for _, raw := range strings.Split(compose, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		if indent == 0 {
			inServices = trimmed == "services:"
			servicesSeen = servicesSeen || inServices
			inTestPG = false
		} else if inServices {
			if levelIndent == -1 {
				levelIndent = indent
			}
			if indent == levelIndent {
				key := strings.Trim(strings.TrimSuffix(trimmed, ":"), `"'`)
				inTestPG = strings.HasSuffix(trimmed, ":") && key == "test-pg"
			}
		}
		if !fltImageWordRe.MatchString(raw) {
			continue
		}
		m := fltComposeKeyRe.FindStringSubmatch(raw)
		if m != nil && inServices && inTestPG && indent == 2*levelIndent && strings.Count(raw, "image") == 1 {
			directImage++
			rest, _, _ := strings.Cut(m[1], " #")
			image = strings.Trim(strings.TrimSpace(rest), `"'`)
			continue
		}
		otherImages++
	}
	if !servicesSeen {
		problems = append(problems, "compose.yaml has no `services:` at column 0")
	}
	if directImage != 1 {
		problems = append(problems, "test-pg must have exactly one direct `image:` (found "+strconv.Itoa(directImage)+")")
	}
	if otherImages != 0 {
		problems = append(problems, "an image is named outside services.test-pg.image ("+strconv.Itoa(otherImages)+" line(s))")
	}
	if directImage == 1 && !composePGRe.MatchString(image) {
		problems = append(problems, "image is not postgres:16.x-alpine@sha256:<digest>: "+image)
	}
	return problems
}

// postgresImageLines returns the lines that name a Postgres image, with
// URL spans (connection strings) removed first.
func postgresImageLines(text string) []string {
	var hits []string
	for _, line := range strings.Split(text, "\n") {
		stripped := urlSpanRe.ReplaceAllString(line, "")
		if pgImageShapeRe.MatchString(stripped) || pgDockerRunRe.MatchString(stripped) || pgImageKeyRe.MatchString(stripped) {
			hits = append(hits, strings.TrimSpace(line))
		}
	}
	return hits
}

func readImagePinFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}

const imgGoodGoMod = "module m\n\ngo 1.27\n\ntoolchain go1.27.5\n"

const imgGoodDockerfile = `FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
ENV GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN test "$(go env GOVERSION)" = "$(awk '/^toolchain /{print $2}' go.mod)"
COPY . .
`

func TestDockerfileProblems_Cases(t *testing.T) {
	digest := "d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f"
	cases := []struct {
		name       string
		dockerfile string
		gomod      string
		wantSub    string // "" means no problems
	}{
		{"good", imgGoodDockerfile, imgGoodGoMod, ""},
		{"floating tag", strings.Replace(imgGoodDockerfile, "1.27.5-bookworm@sha256:"+digest, "1.27-bookworm", 1), imgGoodGoMod, "FROM is not"},
		{"no digest", strings.Replace(imgGoodDockerfile, "@sha256:"+digest, "", 1), imgGoodGoMod, "FROM is not"},
		{"release differs from go.mod", imgGoodDockerfile, strings.Replace(imgGoodGoMod, "go1.27.5", "go1.27.6", 1), "differs from go.mod"},
		{"no toolchain line", imgGoodDockerfile, "module m\n\ngo 1.27\n", "no exact `toolchain"},
		{"no GOTOOLCHAIN=local", strings.Replace(imgGoodDockerfile, "ENV GOTOOLCHAIN=local\n", "", 1), imgGoodGoMod, "GOTOOLCHAIN=local missing"},
		{"no version check", strings.Replace(imgGoodDockerfile, "RUN test \"$(go env GOVERSION)\" = \"$(awk '/^toolchain /{print $2}' go.mod)\"\n", "", 1), imgGoodGoMod, "no RUN step"},
		{"check before go.mod copy", "FROM golang:1.27.5-bookworm@sha256:" + digest + "\nENV GOTOOLCHAIN=local\nRUN test \"$(go env GOVERSION)\" = \"$(awk '/^toolchain /{print $2}' go.mod)\"\nCOPY go.mod go.sum ./\n", imgGoodGoMod, "before go.mod is copied"},
		{"check only echoes", strings.Replace(imgGoodDockerfile, "RUN test ", "RUN echo ", 1), imgGoodGoMod, "no RUN step"},
		{"check swallowed by || true", strings.Replace(imgGoodDockerfile, "go.mod)\"\n", "go.mod)\" || true\n", 1), imgGoodGoMod, "no RUN step"},
		{"check in a comment", strings.Replace(imgGoodDockerfile, "RUN test ", "# RUN test ", 1), imgGoodGoMod, "no RUN step"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(dockerfileProblems(c.dockerfile, c.gomod), "; ")
			if c.wantSub == "" && got != "" {
				t.Fatalf("unexpected problems: %s", got)
			}
			if c.wantSub != "" && !strings.Contains(got, c.wantSub) {
				t.Fatalf("problems %q lack %q", got, c.wantSub)
			}
		})
	}
}

func TestComposeProblems_Cases(t *testing.T) {
	digest := "4327b9fd295502f326f44153a1045a7170ddbfffed1c3829798328556cfd09e2"
	good := "services:\n  test-pg:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n"
	cases := []struct {
		name, compose, wantSub string
	}{
		{"good", good, ""},
		{"floating tag", "services:\n  test-pg:\n    image: postgres:16-alpine\n", "image is not"},
		{"latest", "services:\n  test-pg:\n    image: postgres:latest\n", "image is not"},
		{"no digest", strings.Replace(good, "@sha256:"+digest, "", 1), "image is not"},
		{"other major", strings.Replace(good, "16.11", "17.2", 1), "image is not"},
		{"no image", "services:\n  test-pg:\n", "exactly one direct"},
		{"wrong service", strings.Replace(good, "test-pg", "db", 1), "exactly one direct"},
		{"renamed service, test-pg only in a comment", "# test-pg: migrated to db\nservices:\n  # test-pg:\n  db:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"test-pg exists but another service owns the image", "services:\n  test-pg:\n    ports:\n      - \"55432:5432\"\n  db:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"image outside services", "x-test-pg:\n  image: postgres:16.11-alpine@sha256:" + digest + "\nservices:\n  test-pg:\n    ports: []\n", "outside services.test-pg.image"},
		{"test-pg with more keys before image", "services:\n  test-pg:\n    environment:\n      POSTGRES_DB: munchbot\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", ""},
		{"quoted image key under another service", good + "  db:\n    \"image\": postgres:latest\n", "outside services.test-pg.image"},
		{"pinned value only under test-pg.labels", "services:\n  test-pg:\n    labels:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"labels image beside the direct image", good + "    labels:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "outside services.test-pg.image"},
		{"image nested deeper under test-pg", "services:\n  test-pg:\n    deploy:\n      x:\n        image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"image as a label value", good + "    labels:\n      - \"image=postgres\"\n", "outside services.test-pg.image"},
		{"two direct images", good + "    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"services not at column 0", "  services:\n    test-pg:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "no `services:` at column 0"},
		{"test-pg two levels under services", "services:\n  group:\n    test-pg:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"wider indent, still one level each", "services:\n    test-pg:\n        image: postgres:16.11-alpine@sha256:" + digest + "\n", ""},
		{"image in another top-level section", good + "volumes:\n  image: {}\n", "outside services.test-pg.image"},
		{"quoted service and key", "services:\n  \"test-pg\":\n    'image': \"postgres:16.11-alpine@sha256:" + digest + "\"\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(composeProblems(c.compose), "; ")
			if c.wantSub == "" && got != "" {
				t.Fatalf("unexpected problems: %s", got)
			}
			if c.wantSub != "" && !strings.Contains(got, c.wantSub) {
				t.Fatalf("problems %q lack %q", got, c.wantSub)
			}
		})
	}
}

func TestPostgresImageLines_Cases(t *testing.T) {
	kept := []string{
		"     `postgres://user:pass@host:5432/munchbot?sslmode=disable`.",
		`MUNCHBOT_TEST_DATABASE_URL="postgres://postgres:munchbot@localhost:55432/munchbot?sslmode=disable" \`,
		`//	MUNCHBOT_TEST_DATABASE_URL="postgres://postgres:munchbot@localhost:55432/munchbot?sslmode=disable" go test ./internal/store/... -v`,
		"The Postgres-backed tests in `internal/store` are skipped",
		"docker compose up -d test-pg",
	}
	refused := []string{
		"  -p 55432:5432 postgres:16-alpine",
		"docker run -d -e POSTGRES_PASSWORD=munchbot postgres",
		"image: postgres:16.11-alpine",
		"docker pull docker.io/library/postgres:16",
		"FROM postgres@sha256:abcd",
		"  image: postgres",
	}
	for _, l := range kept {
		if got := postgresImageLines(l); len(got) != 0 {
			t.Errorf("connection string/prose wrongly refused: %q", l)
		}
	}
	for _, l := range refused {
		if got := postgresImageLines(l); len(got) != 1 {
			t.Errorf("image reference not refused: %q", l)
		}
	}
}

// Claim 1.5: this repo's Dockerfile and go.mod.
func TestRepoDockerfile(t *testing.T) {
	if p := dockerfileProblems(readImagePinFile(t, "Dockerfile"), readImagePinFile(t, "go.mod")); len(p) != 0 {
		t.Fatalf("Dockerfile: %s", strings.Join(p, "; "))
	}
}

// Claim 1.6: compose.yaml is the one place the Postgres image is named.
func TestRepoComposeIsTheOnlyPostgresImage(t *testing.T) {
	if p := composeProblems(readImagePinFile(t, "compose.yaml")); len(p) != 0 {
		t.Fatalf("compose.yaml: %s", strings.Join(p, "; "))
	}
	for _, f := range []string{"README.md", "internal/store/store_integration_test.go"} {
		if hits := postgresImageLines(readImagePinFile(t, f)); len(hits) != 0 {
			t.Errorf("%s names a Postgres image outside compose.yaml: %q", f, hits)
		}
	}
}
