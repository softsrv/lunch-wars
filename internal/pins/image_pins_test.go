package pins

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

// composeImageKey is one mapping key `image` found anywhere in compose.yaml:
// its key path from the document root (a sequence item is "[i]") and its value.
type composeImageKey struct {
	path  []string
	value *yaml.Node
}

// composeImageKeys decodes compose.yaml with a YAML parser (never by reading
// indentation or line shape) and walks the whole tree, block or flow style,
// mappings and sequences, returning the document's root node (nil when the
// file holds no document), every `image` key with its path and value, and the
// problems that make the file unreadable for the pin checks: a decode error,
// more than one document, or an alias or `<<` merge key anywhere (they could
// supply an image the walk does not see as written, so they fail closed).
func composeImageKeys(compose string) (*yaml.Node, []composeImageKey, []string) {
	var docs []*yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(compose))
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, []string{"compose.yaml is not valid YAML: " + err.Error()}
		}
		docs = append(docs, &doc)
	}
	if len(docs) > 1 {
		return nil, nil, []string{"compose.yaml holds " + strconv.Itoa(len(docs)) + " YAML documents, want one"}
	}
	if len(docs) == 0 {
		return nil, nil, nil
	}
	var keys []composeImageKey
	var problems []string
	walkComposeNode(docs[0], nil, &keys, &problems)
	var root *yaml.Node
	if len(docs[0].Content) == 1 {
		root = docs[0].Content[0]
	}
	return root, keys, problems
}

func walkComposeNode(n *yaml.Node, path []string, keys *[]composeImageKey, problems *[]string) {
	at := func() string {
		if len(path) == 0 {
			return "the root"
		}
		return strings.Join(path, ".")
	}
	child := func(seg string) []string {
		return append(append([]string(nil), path...), seg)
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			walkComposeNode(c, path, keys, problems)
		}
	case yaml.AliasNode:
		*problems = append(*problems, "alias at "+at()+" is not supported (fail closed)")
	case yaml.SequenceNode:
		for i, c := range n.Content {
			walkComposeNode(c, child("["+strconv.Itoa(i)+"]"), keys, problems)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode {
				*problems = append(*problems, "non-scalar mapping key at "+at()+" is not supported (fail closed)")
				walkComposeNode(k, path, keys, problems)
				walkComposeNode(v, path, keys, problems)
				continue
			}
			if k.Tag == "!!merge" || k.Value == "<<" {
				*problems = append(*problems, "`<<` merge key at "+at()+" is not supported (fail closed)")
				continue
			}
			p := child(k.Value)
			if k.Value == "image" {
				*keys = append(*keys, composeImageKey{path: p, value: v})
			}
			walkComposeNode(v, p, keys, problems)
		}
	}
}

// composeMapValue returns the value of key in mapping m (nil when m is not a
// mapping or has no such key).
func composeMapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// composeProblems lists every way compose.yaml fails claim 1.6: the decoded
// document must have a `services` mapping holding a `test-pg` service whose
// direct `image` (services.test-pg.image) exists exactly once and is a scalar,
// in any quoting style, naming postgres:16.<n>-alpine@sha256:<digest>. Any
// other `image` key, at any depth and in any style, is a problem.
func composeProblems(compose string) []string {
	root, keys, problems := composeImageKeys(compose)
	services := composeMapValue(root, "services")
	if services == nil || services.Kind != yaml.MappingNode {
		problems = append(problems, "compose.yaml has no `services` mapping")
	} else if pg := composeMapValue(services, "test-pg"); pg == nil || pg.Kind != yaml.MappingNode {
		problems = append(problems, "services has no `test-pg` service mapping")
	}
	direct := 0
	var image *yaml.Node
	for _, k := range keys {
		if slices.Equal(k.path, []string{"services", "test-pg", "image"}) {
			direct++
			image = k.value
			continue
		}
		problems = append(problems, "an image is named outside services.test-pg.image: "+strings.Join(k.path, "."))
	}
	if direct != 1 {
		problems = append(problems, "test-pg must have exactly one direct `image` (found "+strconv.Itoa(direct)+")")
	} else if image.Kind != yaml.ScalarNode || !composePGRe.MatchString(image.Value) {
		problems = append(problems, "image is not postgres:16.x-alpine@sha256:<digest>: "+image.Value)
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
		{"no image", "services:\n  test-pg:\n    ports: []\n", "exactly one direct"},
		{"test-pg with a null body", "services:\n  test-pg:\n", "no `test-pg` service mapping"},
		{"wrong service", strings.Replace(good, "test-pg", "db", 1), "exactly one direct"},
		{"renamed service, test-pg only in a comment", "# test-pg: migrated to db\nservices:\n  # test-pg:\n  db:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"test-pg exists but another service owns the image", "services:\n  test-pg:\n    ports:\n      - \"55432:5432\"\n  db:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"image outside services", "x-test-pg:\n  image: postgres:16.11-alpine@sha256:" + digest + "\nservices:\n  test-pg:\n    ports: []\n", "outside services.test-pg.image"},
		{"test-pg with more keys before image", "services:\n  test-pg:\n    environment:\n      POSTGRES_DB: munchbot\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", ""},
		{"quoted image key under another service", good + "  db:\n    \"image\": postgres:latest\n", "outside services.test-pg.image"},
		{"pinned value only under test-pg.labels", "services:\n  test-pg:\n    labels:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"labels image beside the direct image", good + "    labels:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "outside services.test-pg.image"},
		{"image nested deeper under test-pg", "services:\n  test-pg:\n    deploy:\n      x:\n        image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		// The parser decides structure: `image=postgres` in a label list is a
		// string value, not an image key, so it names no image and passes.
		{"image=postgres as a label value is not an image key", good + "    labels:\n      - \"image=postgres\"\n", ""},
		{"two direct images", good + "    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		// The parser decides structure: a uniformly indented document whose
		// root key is `services` is the same mapping as one at column 0.
		{"services indented uniformly still parses as the root services", "  services:\n    test-pg:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", ""},
		{"test-pg two levels under services", "services:\n  group:\n    test-pg:\n      image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"wider indent, still one level each", "services:\n    test-pg:\n        image: postgres:16.11-alpine@sha256:" + digest + "\n", ""},
		{"image in another top-level section", good + "volumes:\n  image: {}\n", "outside services.test-pg.image"},
		{"quoted service and key", "services:\n  \"test-pg\":\n    'image': \"postgres:16.11-alpine@sha256:" + digest + "\"\n", ""},
		// The review's case: unequal indentation steps put a pinned image under
		// labels, with no direct image on the service.
		{"unequal indents: label image at 4, labels at 3, test-pg at 2", "services:\n  test-pg:\n   labels:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", "exactly one direct"},
		{"unequal indents: label image also outside", "services:\n  test-pg:\n   labels:\n    image: postgres:16.11-alpine@sha256:" + digest + "\n", "outside services.test-pg.image"},
		{"flow-style sidecar latest beside a good test-pg", good + "  cache: {image: redis:latest}\n", "outside services.test-pg.image"},
		{"quoted image key with a pinned value under another service", good + "  db:\n    \"image\": postgres:16.11-alpine@sha256:" + digest + "\n", "outside services.test-pg.image"},
		{"services is an empty flow mapping", "services: {}\n", "no `test-pg` service mapping"},
		{"no services at all", "volumes:\n  data: {}\n", "no `services` mapping"},
		{"image in a top-level x- section", good + "x-base:\n  image: postgres:16.11-alpine@sha256:" + digest + "\n", "outside services.test-pg.image"},
		{"alias for the image", "x-img: &img postgres:16.11-alpine@sha256:" + digest + "\nservices:\n  test-pg:\n    image: *img\n", "alias"},
		{"merge key supplies the image", "x-base: &base\n  image: postgres:16.11-alpine@sha256:" + digest + "\nservices:\n  test-pg:\n    <<: *base\n", "merge key"},
		{"two documents", good + "---\n" + good, "YAML documents"},
		{"invalid YAML", "services:\n  test-pg:\n    image: [unclosed\n", "not valid YAML"},
		{"empty file", "", "no `services` mapping"},
		{"extra keys around image", "services:\n  test-pg:\n    environment:\n      A: b\n    image: postgres:16.11-alpine@sha256:" + digest + "\n    ports:\n      - \"55432:5432\"\n", ""},
		{"pinned flow-style test-pg", "services:\n  test-pg: {image: \"postgres:16.11-alpine@sha256:" + digest + "\"}\n", ""},
		{"image value is a mapping", "services:\n  test-pg:\n    image: {name: postgres}\n", "image is not"},
		{"block scalar image floating", "services:\n  test-pg:\n    image: >-\n      postgres:16-alpine\n", "image is not"},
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
