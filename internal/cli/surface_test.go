package cli

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/johnnyrobot/pressbooks-cli/internal/pressbooks"
)

// updateGoldens rewrites the golden files under internal/cli/testdata/
// with whatever the commands currently print. The goldens are generated
// once with -update and committed; a later run without the flag compares
// byte for byte.
var updateGoldens = flag.Bool("update", false, "Rewrite golden files under internal/cli/testdata/")

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateGoldens {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("rewrite golden %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with -update to create it)", path, err)
	}
	if got != string(want) {
		t.Fatalf("output differs from %s\n--- got ---\n%s\n--- want ---\n%s", path, got, want)
	}
}

func surfaceFake() *fakeClient {
	return &fakeClient{}
}

func tocPagesFake() *fakeClient {
	return &fakeClient{
		tocs: map[string]pressbooks.TOC{cliTestBookURL: sampleTOCForCLI()},
	}
}

func tocEmptyFake() *fakeClient {
	return &fakeClient{
		tocs: map[string]pressbooks.TOC{cliTestBookURL: pressbooks.TOC{
			FrontMatter: []pressbooks.TOCItem{
				{ID: 4, Title: "Introduction", Slug: "introduction", Status: "draft", HasPostContent: true,
					Link: "https://books.test/b/front-matter/introduction/"},
			},
		}},
	}
}

func infoFake(formats []string) *fakeClient {
	return &fakeClient{
		books: map[string]pressbooks.Book{
			cliTestBookURL: {
				URL:           cliTestBookURL,
				Title:         "Applied Ecology",
				Subtitle:      "A Field Guide",
				Authors:       []string{"Jane Doe", "John Smith"},
				Language:      "en",
				CopyrightYear: "2026",
				LicenseName:   "CC BY (Attribution)",
				LicenseURL:    "https://creativecommons.org/licenses/by/4.0/",
			},
		},
		tocs:          map[string]pressbooks.TOC{cliTestBookURL: sampleTOCForCLI()},
		exportFormats: map[string][]string{cliTestBookURL: formats},
	}
}

func TestCLISurfaceGolden(t *testing.T) {
	cases := []struct {
		name string
		args []string
		fake func() *fakeClient
	}{
		{"schema-agent", []string{"schema", "--agent"}, surfaceFake},
		{"help-root", []string{"--help"}, surfaceFake},
		{"help-books", []string{"books", "--help"}, surfaceFake},
		{"help-doctor", []string{"doctor", "--help"}, surfaceFake},
		{"help-download", []string{"download", "--help"}, surfaceFake},
		{"help-extract", []string{"extract", "--help"}, surfaceFake},
		{"help-info", []string{"info", "--help"}, surfaceFake},
		{"help-networks", []string{"networks", "--help"}, surfaceFake},
		{"help-schema", []string{"schema", "--help"}, surfaceFake},
		{"help-search", []string{"search", "--help"}, surfaceFake},
		{"help-toc", []string{"toc", "--help"}, surfaceFake},
		{"networks-json", []string{"networks", "--json"}, surfaceFake},
		{"toc-agent-pages", []string{"toc", cliTestBookURL, "--agent"}, tocPagesFake},
		{"toc-agent-empty", []string{"toc", cliTestBookURL, "--agent"}, tocEmptyFake},
		{"info-plain-with-exports", []string{"info", cliTestBookURL}, func() *fakeClient { return infoFake([]string{"pdf", "epub"}) }},
		{"info-plain-no-formats", []string{"info", cliTestBookURL}, func() *fakeClient { return infoFake([]string{}) }},
		{"info-plain-no-exports-flag", []string{"info", cliTestBookURL, "--no-exports"}, func() *fakeClient { return infoFake([]string{"pdf", "epub"}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := executeWithFake(t, tc.fake(), tc.args...)
			if err != nil {
				t.Fatalf("%v: %v; stderr=%s", tc.args, err, stderr)
			}
			checkGolden(t, tc.name+".golden", stdout)
		})
	}
}

// TestTOCAgentEmptyBookContainsEmptyData pins the empty-book case directly:
// the agent response must carry "data":[] (not null) when the TOC has no
// extractable page.
func TestTOCAgentEmptyBookContainsEmptyData(t *testing.T) {
	stdout, _, err := executeWithFake(t, tocEmptyFake(), "toc", cliTestBookURL, "--agent")
	if err != nil {
		t.Fatalf("toc --agent: %v", err)
	}
	if !strings.Contains(stdout, `"data":[]`) {
		t.Fatalf("empty book must print \"data\":[], got: %s", stdout)
	}
}
