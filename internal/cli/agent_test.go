package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/johnnyrobot/pressbooks-cli/internal/pressbooks"
)

func TestSchemaEmitsOneCompactLine(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := executeArgs([]string{"schema", "--agent"}, &stdout, &stderr); err != nil {
		t.Fatalf("schema --agent: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
	if strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("agent JSON must be one compact line, got %q", stdout.String())
	}
	var got struct {
		SchemaVersion string `json:"schema_version"`
		OK            bool   `json:"ok"`
		Data          struct {
			Commands []struct {
				Name string `json:"name"`
			} `json:"commands"`
			ErrorCodes []struct {
				Code      string `json:"code"`
				Retryable bool   `json:"retryable"`
				Meaning   string `json:"meaning"`
			} `json:"error_codes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if got.SchemaVersion != agentSchemaVersion || !got.OK {
		t.Fatalf("unexpected envelope: %#v", got)
	}
	if len(got.Data.Commands) != 9 {
		t.Fatalf("got %d commands, want 9", len(got.Data.Commands))
	}
	// The Minor fix: schema --agent must publish every error code the tool
	// can emit, with a meaning for each, so an agent that reads this once can
	// discover the rest without guessing from a hardcoded "for example" list.
	if len(got.Data.ErrorCodes) == 0 {
		t.Fatal("schema must publish error_codes")
	}
	for _, code := range got.Data.ErrorCodes {
		if code.Code == "" || code.Meaning == "" {
			t.Fatalf("error_codes entry missing code or meaning: %#v", code)
		}
	}
}

// A harness that captures only stdout must still receive a structured failure.
func TestAgentErrorsGoToStdoutWithANonzeroExit(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := executeArgs([]string{"does-not-exist", "--agent"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !ErrorAlreadyReported(err) {
		t.Fatalf("agent error should be marked reported: %v", err)
	}
	if ExitCode(err) == 0 {
		t.Fatal("an agent error must still exit nonzero")
	}
	if stderr.Len() != 0 {
		t.Fatalf("agent errors belong on stdout, stderr had: %s", stderr.String())
	}
	var got struct {
		OK    bool `json:"ok"`
		Error struct {
			Code       string `json:"code"`
			Suggestion string `json:"suggestion"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if got.OK || got.Error.Code != "unknown_command" || got.Error.Suggestion == "" {
		t.Fatalf("unexpected error payload: %#v", got)
	}
}

func TestAgentWindowPaginates(t *testing.T) {
	start, end, meta, err := agentWindow(37, 0, 0, 5, 100)
	if err != nil {
		t.Fatal(err)
	}
	if start != 0 || end != 5 || !meta.HasMore || meta.NextOffset == nil || *meta.NextOffset != 5 {
		t.Fatalf("first window = %#v (%d..%d)", meta, start, end)
	}
	_, end, meta, err = agentWindow(37, 35, 5, 5, 100)
	if err != nil {
		t.Fatal(err)
	}
	if end != 37 || meta.HasMore || meta.NextOffset != nil {
		t.Fatalf("last window = %#v", meta)
	}
	if _, _, _, err := agentWindow(37, 0, 500, 5, 100); err == nil {
		t.Fatal("a limit above the maximum should be refused")
	}
	if _, _, _, err := agentWindow(37, -1, 5, 5, 100); err == nil {
		t.Fatal("a negative offset should be refused")
	}
}

type classifyAgentErrorRow struct {
	name           string
	err            error
	code           string
	retryable      bool
	wantSuggestion bool
}

func classifyAgentErrorRows() []classifyAgentErrorRow {
	return []classifyAgentErrorRow{
		{"agentInputError", &agentInputError{Code: "invalid_offset", Message: "offset must be zero or greater", Suggestion: "Use --offset 0 for the first result page."}, "invalid_offset", false, true},
		{"ErrBlocked", fmt.Errorf("https://books.test/b/: %w", pressbooks.ErrBlocked), "blocked_by_host", true, true},
		{"ErrNoAPI", fmt.Errorf("https://books.test/b/: %w", pressbooks.ErrNoAPI), "network_not_found", false, true},
		{"ErrBookNotFound", fmt.Errorf("book %s: %w", "https://books.test/b/", pressbooks.ErrBookNotFound), "book_not_found", false, true},
		{"ErrPageNotFound", fmt.Errorf("page %d: %w", 7, pressbooks.ErrPageNotFound), "page_not_found", false, true},
		{"unknownCommand", errors.New(`unknown command "bogus" for "pressbooks-pp-cli"`), "unknown_command", false, true},
		{"invalidArgumentsUnknownFlag", errors.New("unknown flag: --bogus"), "invalid_arguments", false, true},
		{"invalidArgumentsAccepts", errors.New("accepts 1 arg(s), received 0"), "invalid_arguments", false, true},
		{"bookNotFoundSubstring", errors.New(`book "https://books.test/b/" not found: 404`), "book_not_found", false, true},
		{"pageNotFoundSubstring", errors.New(`page "7" not found: 404`), "page_not_found", false, true},
		{"exportUnavailable", errors.New("export unavailable: pdf"), "export_unavailable", false, true},
		{"timeout", fmt.Errorf("request: %w", context.DeadlineExceeded), "timeout", true, true},
		{"rateLimited", errors.New("http 429 from host"), "rate_limited", true, true},
		{"upstreamError", errors.New("http 503 from host"), "upstream_error", true, true},
		{"networkError", &net.DNSError{Err: "no such host", Name: "example.test", IsNotFound: true}, "network_error", true, true},
		{"fileError", &os.PathError{Op: "open", Path: "/tmp/nope", Err: errors.New("permission denied")}, "file_error", false, true},
		{"operationFailed", errors.New("something odd happened"), "operation_failed", false, false},
	}
}

// TestClassifyAgentErrorTable pins one row per branch of classifyAgentError
// (agent.go).
func TestClassifyAgentErrorTable(t *testing.T) {
	for _, tc := range classifyAgentErrorRows() {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyAgentError(tc.err)
			if got.Code != tc.code {
				t.Errorf("Code = %q, want %q", got.Code, tc.code)
			}
			if got.Retryable != tc.retryable {
				t.Errorf("Retryable = %v, want %v", got.Retryable, tc.retryable)
			}
			if tc.wantSuggestion && got.Suggestion == "" {
				t.Errorf("Suggestion is empty, want one")
			}
		})
	}
}

// TestClassifyAgentErrorMatchesSchema pins every code the WP-05 table
// produces to the Retryable value currentAgentSchema() documents for that
// code. The docdrift guards keep the schema honest about which codes exist;
// this is the other half: emitted Retryable must agree with documented
// Retryable, so an agent that retries on the documented value never retries
// wrongly.
func TestClassifyAgentErrorMatchesSchema(t *testing.T) {
	documented := map[string]bool{}
	for _, doc := range currentAgentSchema().ErrorCodes {
		documented[doc.Code] = doc.Retryable
	}
	for _, tc := range classifyAgentErrorRows() {
		t.Run(tc.name, func(t *testing.T) {
			want, ok := documented[tc.code]
			if !ok {
				t.Fatalf("code %q is not documented in currentAgentSchema().ErrorCodes", tc.code)
			}
			got := classifyAgentError(tc.err)
			if got.Retryable != want {
				t.Errorf("code %q: emitted Retryable = %v, documented = %v", tc.code, got.Retryable, want)
			}
		})
	}
}

// TestClassifyAgentErrorFromCobraErrors produces the cobra rows from real
// cobra errors through executeWithFake: a bad command, a bad flag, and a
// wrong argument count.
func TestClassifyAgentErrorFromCobraErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		code string
	}{
		{"badCommand", []string{"not-a-command"}, "unknown_command"},
		{"badFlag", []string{"books", "--bogus-flag"}, "invalid_arguments"},
		{"wrongArgumentCount", []string{"toc"}, "invalid_arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := executeWithFake(t, &fakeClient{}, tc.args...)
			if err == nil {
				t.Fatalf("expected an error from %v", tc.args)
			}
			got := classifyAgentError(err)
			if got.Code != tc.code {
				t.Errorf("Code = %q, want %q (err: %v)", got.Code, tc.code, err)
			}
			if got.Suggestion == "" {
				t.Errorf("Suggestion is empty")
			}
		})
	}
}
