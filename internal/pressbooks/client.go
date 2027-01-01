package pressbooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// UserAgent is browser-shaped because these hosts answer a bare tool name
	// with 403, and identifying, with a contact URL, because pretending to be
	// someone's browser would be worse.
	UserAgent = "Mozilla/5.0 (compatible; pressbooks-pp-cli/0.1; +https://github.com/johnnyrobot/pressbooks-cli)"

	// MaxAttempts counts the first try, not just the retries.
	MaxAttempts = 3
	// BaseBackoff is the wait before the second attempt; each further wait doubles.
	BaseBackoff = 500 * time.Millisecond
	// maxRetryAfter caps how long a host's own Retry-After header can make
	// this client wait: these hosts sometimes ask for minutes, and blocking a
	// CLI invocation that long is worse than failing, so past this the wait
	// is refused.
	maxRetryAfter = 30 * time.Second

	// forbiddenRetryLimit is how many times a 403 is tried before being
	// reported as ErrBlocked. Deliberately smaller than MaxAttempts: a single
	// 403 is not proof a host refuses automated clients (a shared backend
	// under momentary rate-limit pressure answers 403 too and typically
	// recovers within one retry); a truly Cloudflare-fronted host, such as
	// pressbooks.pub, still 403s on the retry.
	forbiddenRetryLimit = 2
)

// ErrBlocked means a 403 survived forbiddenRetryLimit attempts: the host
// refuses automated clients, or is rate-limiting them for long enough that
// this retry budget could not tell the difference. It is treated as permanent
// for the purposes of this crawl.
var ErrBlocked = errors.New("host is refusing automated requests")

// ErrNoAPI means the host answered, but serves no Pressbooks v2 API.
var ErrNoAPI = errors.New("host serves no Pressbooks v2 API")

// ErrBookNotFound means a book's own API endpoints answered 404: most often
// because the book's slug does not exist on that host. It is a typed sentinel,
// not a substring match, precisely because a host's own 404 page is free to
// say almost anything — including, on a real host, an HTML page titled "Page
// not found" for a missing *book*.
var ErrBookNotFound = errors.New("book not found")

// ErrPageNotFound means a specific page within an otherwise-found book could
// not be located. It is returned by wrapPageNotFound in extract.go when a
// page-content fetch gets a 404.
var ErrPageNotFound = errors.New("page not found")

// StatusError is a response the client gave up on.
type StatusError struct {
	URL    string
	Status int
	Body   string
}

func (e StatusError) Error() string {
	body := e.Body
	// A host's error page is free to say anything, and some run to
	// kilobytes of doctype, meta tags and inline scripts — none of it useful
	// to an agent parsing this message. looksLikeHTML is the same sniff
	// Client.do and Download use; reused here rather than duplicated.
	if looksLikeHTML("", []byte(body)) {
		body = "(HTML error page omitted)"
	}
	if body == "" {
		return fmt.Sprintf("GET %s: HTTP %d", e.URL, e.Status)
	}
	return fmt.Sprintf("GET %s: HTTP %d: %s", e.URL, e.Status, body)
}

type Client struct {
	httpClient *http.Client
	// downloadClient has no whole-request deadline. Book exports run to
	// hundreds of megabytes and http.Client.Timeout covers the body read, so a
	// shared client would abort a large transfer partway through. A response
	// header timeout still fails fast when the server itself is unresponsive.
	downloadClient *http.Client
	cacheTTL       time.Duration
	backoff        time.Duration
	// baseScheme is https everywhere except in tests, which serve plain HTTP
	// from an httptest server and set this to "http".
	baseScheme string
}

func New(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = timeout
	return &Client{
		httpClient:     &http.Client{Timeout: timeout},
		downloadClient: &http.Client{Transport: transport},
		cacheTTL:       DefaultCacheTTL,
		backoff:        BaseBackoff,
	}
}

// SetCacheTTL bounds how long a cached catalog may be reused. Zero disables
// reading from the cache, which is what --no-cache and doctor need.
func (c *Client) SetCacheTTL(ttl time.Duration) { c.cacheTTL = ttl }

func (c *Client) do(ctx context.Context, method, rawURL, accept string) (*http.Response, error) {
	var lastErr error
	// forbidden counts 403 responses specifically, separately from the loop's
	// general attempt index, so a 403 gets one retry regardless of what came
	// before it in this call — a retryable 5xx on an earlier attempt must not
	// eat into that budget.
	var forbidden int
	for attempt := range MaxAttempts {
		wait := c.backoff * (1 << attempt)
		req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", UserAgent)
		req.Header.Set("Accept", accept)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if attempt+1 >= MaxAttempts {
				return nil, err
			}
		} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		} else {
			status := resp.StatusCode
			// Read before closing: the host's own backoff instruction is the
			// only authoritative timing information it gives us; guessing with
			// exponential backoff means retrying too early or needlessly late.
			serverWait, serverAsked := retryAfter(resp.Header.Get("Retry-After"))
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			_ = resp.Body.Close()
			if serverAsked && serverWait > maxRetryAfter {
				if status == http.StatusForbidden {
					return nil, fmt.Errorf("%s: %w", rawURL, ErrBlocked)
				}
				return nil, StatusError{URL: rawURL, Status: status, Body: strings.TrimSpace(string(body))}
			}
			if serverAsked {
				wait = serverWait
			}
			statusErr := StatusError{URL: rawURL, Status: status, Body: strings.TrimSpace(string(body))}

			if status == http.StatusNotFound && strings.Contains(string(body), "rest_no_route") {
				return nil, fmt.Errorf("%s: %w", rawURL, ErrNoAPI)
			}
			if status == http.StatusForbidden {
				forbidden++
				lastErr = fmt.Errorf("%s: %w", rawURL, ErrBlocked)
				if forbidden >= forbiddenRetryLimit || attempt+1 >= MaxAttempts {
					return nil, lastErr
				}
			} else {
				lastErr = statusErr
				if !retryableStatus(status) || attempt+1 >= MaxAttempts {
					return nil, statusErr
				}
			}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, lastErr
}

// retryAfter parses the Retry-After header, which RFC 9110 allows in either
// form: a count of seconds, or an HTTP date. A malformed or absent value is
// reported as absent, so the caller keeps its own backoff.
func retryAfter(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if when, err := http.ParseTime(v); err == nil {
		d := max(time.Until(when), 0)
		return d, true
	}
	return 0, false
}

// retryableStatus is true when the server asked us to slow down or broke.
func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

func (c *Client) Get(ctx context.Context, rawURL string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, rawURL, "application/json, text/html;q=0.9, */*;q=0.8")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return io.ReadAll(resp.Body)
}

// GetJSON decodes a JSON response and returns its headers, which is how the
// catalog crawl reads X-WP-Total.
func (c *Client) GetJSON(ctx context.Context, rawURL string, v any) (http.Header, error) {
	resp, err := c.do(ctx, http.MethodGet, rawURL, "application/json, */*;q=0.8")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	// Decode before classifying. A body that decodes as JSON is never a
	// challenge page, even when a mangled server header mislabels it
	// text/html; only a body that fails to decode is checked for the
	// challenge shape, so a real challenge page is still replaced with the
	// real cause.
	if err := json.Unmarshal(body, v); err != nil {
		if looksLikeHTML(resp.Header.Get("Content-Type"), body) {
			return nil, fmt.Errorf("%s: %w", rawURL, ErrBlocked)
		}
		return nil, fmt.Errorf("decode %s: %w", rawURL, err)
	}
	return resp.Header, nil
}

func looksLikeHTML(contentType string, body []byte) bool {
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && mediaType == "text/html" {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	return bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<!doctype html")) ||
		bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<html"))
}

// Head reports a status without transferring a body. Export availability is
// probed this way: a format a book offers answers 200, one it does not answers
// 500. A 403 means the host is refusing this client altogether, not answering
// honestly about this one format, so it is reported as ErrBlocked rather than
// folded into "not offered".
func (c *Client) Head(ctx context.Context, rawURL string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, fmt.Errorf("%s: %w", rawURL, ErrBlocked)
	}
	return resp.StatusCode, nil
}

// Download streams rawURL into w rather than buffering it, and returns the
// bytes written and the filename the server suggested.
func (c *Client) Download(ctx context.Context, rawURL string, w io.Writer) (int64, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := c.downloadClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden {
		return 0, "", fmt.Errorf("%s: %w", rawURL, ErrBlocked)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return 0, "", StatusError{URL: rawURL, Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}

	body := io.Reader(resp.Body)
	// A 200 challenge page is indistinguishable from a real export by status
	// alone. The xhtml export is itself genuinely HTML-shaped, so only a
	// response to a request for some other kind is second-guessed; sniffing a
	// bounded prefix keeps a hundred-megabyte export streaming.
	if !expectsHTMLExport(rawURL) {
		peek := make([]byte, htmlSniffLen)
		n, _ := io.ReadFull(resp.Body, peek)
		peek = peek[:n]
		if looksLikeHTML(resp.Header.Get("Content-Type"), peek) {
			return 0, "", fmt.Errorf("%s: %w", rawURL, ErrBlocked)
		}
		body = io.MultiReader(bytes.NewReader(peek), resp.Body)
	}

	written, err := io.Copy(w, body)
	return written, filenameFrom(resp.Header.Get("Content-Disposition")), err
}

// htmlSniffLen bounds how much of a response Download peeks before deciding
// whether it looks like a challenge page: enough to catch a doctype or an
// opening html tag, far smaller than any real export.
const htmlSniffLen = 512

// expectsHTMLExport reports whether rawURL requested an export kind whose
// legitimate output is HTML, per BookRef.ExportURL's "type" query parameter.
// xhtml and htmlbook are; every other kind is not, so an HTML response to one
// of those is always a challenge page, never a legitimate export. This set
// must stay in step with the export kinds the tool offers.
func expectsHTMLExport(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Query().Get("type")) {
	case "xhtml", "htmlbook":
		return true
	default:
		return false
	}
}

// filenameFrom returns the filename the server suggested, sanitized to a bare
// base name. mime.ParseMediaType does no path sanitization: a hostile or
// broken host can send "../../../../tmp/pwned.pdf" or an RFC 5987 percent-
// encoded traversal, and a caller that joins the result onto an output
// directory would write wherever the server said to. Returning "" for anything
// that is not a plain, visible file name lets the caller fall back to a name
// it derives itself.
func filenameFrom(disposition string) string {
	if disposition == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(disposition)
	if err != nil {
		return ""
	}
	name := filepath.Base(params["filename"])
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return ""
	}
	return name
}
