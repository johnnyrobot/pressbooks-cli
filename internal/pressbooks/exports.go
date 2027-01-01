package pressbooks

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
)

// ExportKinds are the publisher export formats Pressbooks can serve, in the
// order they are reported. Availability is per book: a live probe found pdf,
// print_pdf, epub, mobi, xhtml and wxr present on one book while odt and
// htmlbook answered 500 on the same book.
var ExportKinds = []string{"pdf", "print_pdf", "epub", "mobi", "xhtml", "htmlbook", "odt", "wxr"}

// IsExportKind reports whether kind is one of the publisher export formats
// this tool knows how to request, as opposed to an extracted-content kind
// such as "text" or "json".
func IsExportKind(kind string) bool {
	return slices.Contains(ExportKinds, kind)
}

// ExportFormats reports which formats a book actually offers, probed
// concurrently with HEAD and bounded by perHostConcurrency — so the answer
// costs no transferred bytes and a few round trips' worth of wall-clock time
// rather than one long one. A format the book offers answers 200; one it does
// not answers 500 — that is the whole availability signal for a healthy host.
// A probe that errors outright (a transport failure, or Head's own 403 ->
// ErrBlocked) says nothing about whether the book offers that format; when
// every probe errors this way, the error is returned instead of an empty list.
func (c *Client) ExportFormats(ctx context.Context, ref BookRef) ([]string, error) {
	available := make([]bool, len(ExportKinds))
	probeErrs := make([]error, len(ExportKinds))
	sem := make(chan struct{}, perHostConcurrency)
	var wg sync.WaitGroup
	for i, kind := range ExportKinds {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			status, err := c.Head(ctx, ref.ExportURL(kind))
			if err != nil {
				probeErrs[i] = err
				return
			}
			available[i] = status == http.StatusOK
		})
	}
	wg.Wait()

	out := make([]string, 0, len(ExportKinds))
	var lastErr error
	failed := 0
	for i, ok := range available {
		if ok {
			out = append(out, ExportKinds[i])
		}
		if probeErrs[i] != nil {
			failed++
			lastErr = probeErrs[i]
		}
	}
	if failed == len(ExportKinds) {
		return nil, fmt.Errorf("probing export formats for %s: %w", ref.URL, lastErr)
	}
	return out, nil
}
