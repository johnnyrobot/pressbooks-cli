package pressbooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	xhtml "golang.org/x/net/html"
)

// latexAlt recognizes a LaTeX-looking alt attribute. Pressbooks renders
// equations to images through QuickLaTeX and keeps the source in the alt
// attribute, so an extractor that ignores images silently drops every equation.
var latexAlt = regexp.MustCompile(`\\[a-zA-Z]+|[_^]\{|\\\(|\\\[|\$\$`)

func isEquationImage(alt string) bool {
	return alt != "" && latexAlt.MatchString(alt)
}

// wrapPageNotFound turns a plain 404 into ErrPageNotFound: matching on the
// status code rather than the body's wording keeps this classification from
// depending on a remote host's own error-page copy.
func wrapPageNotFound(err error, ref BookRef, page Page) error {
	var statusErr StatusError
	if errors.As(err, &statusErr) && statusErr.Status == http.StatusNotFound {
		return fmt.Errorf("page %d in book %s: %w", page.ID, ref.URL, ErrPageNotFound)
	}
	return err
}

// wirePageContent is the shape of one page's own REST resource: only the
// fields this tool needs out of it.
type wirePageContent struct {
	Link  string `json:"link"`
	Title struct {
		Rendered string `json:"rendered"`
	} `json:"title"`
	Content struct {
		Rendered string `json:"rendered"`
	} `json:"content"`
}

// PageContent fetches a page's own REST resource ({APIBase}/{page.Type}/{id})
// and returns its rendered HTML body along with the page's public URL, which
// ExtractPage needs to resolve relative resource URLs against. A 404 is
// wrapped in ErrPageNotFound rather than left as a bare StatusError.
func (c *Client) PageContent(ctx context.Context, ref BookRef, page Page) ([]byte, string, error) {
	var wire wirePageContent
	endpoint := fmt.Sprintf("%s/%s/%d", ref.APIBase(), page.Type, page.ID)
	if _, err := c.GetJSON(ctx, endpoint, &wire); err != nil {
		return nil, "", wrapPageNotFound(err, ref, page)
	}
	pageURL := wire.Link
	if pageURL == "" {
		pageURL = page.URL
	}
	return []byte(wire.Content.Rendered), pageURL, nil
}

// ExtractPage turns a page's rendered HTML into readable text, plus (optionally)
// the cleaned-up HTML and the list of ordinary images. An equation image's alt
// text (its LaTeX source) is inlined into the text stream instead of being
// dropped, since Pressbooks renders every equation as an image.
func ExtractPage(book Book, page Page, pageURL string, body []byte, includeHTML bool) (ExtractedPage, error) {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return ExtractedPage{}, err
	}
	absolutizeResourceURLs(doc, pageURL)
	var htmlBody string
	if includeHTML {
		var b bytes.Buffer
		_ = xhtml.Render(&b, doc)
		htmlBody = b.String()
	}
	return ExtractedPage{
		BookURL:   book.URL,
		BookTitle: book.Title,
		PageID:    page.ID,
		PageType:  page.Type,
		// page.Title already passed through CleanHTMLTitle once, in TOC —
		// cleaning it again here would decode a title whose display text
		// itself contains entity-like syntax a second time.
		PageTitle: page.Title,
		PageSlug:  page.Slug,
		SourceURL: pageURL,
		Text:      NormalizeText(textOf(doc)),
		HTML:      htmlBody,
		Images:    collectImages(doc),
	}, nil
}

// absolutizeResourceURLs rewrites every src, href and poster attribute to an
// absolute URL resolved against pageURL, so saved JSON and HTML still reach a
// page's images after the fact.
func absolutizeResourceURLs(n *xhtml.Node, pageURL string) {
	base, err := url.Parse(pageURL)
	if err != nil {
		return
	}
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.ElementNode {
			for i := range cur.Attr {
				a := &cur.Attr[i]
				if a.Key != "src" && a.Key != "href" && a.Key != "poster" {
					continue
				}
				ref, err := url.Parse(a.Val)
				if err == nil {
					a.Val = base.ResolveReference(ref).String()
				}
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
}

// imgAlt reads an img element's alt attribute.
func imgAlt(n *xhtml.Node) string {
	for _, a := range n.Attr {
		if a.Key == "alt" {
			return a.Val
		}
	}
	return ""
}

// textOf walks the tree collecting readable text: script, style and svg are
// never emitted, block-level elements are separated by newlines, and an
// equation image's alt text (its LaTeX source) is written into the stream in
// place of the image it would otherwise silently drop.
func textOf(n *xhtml.Node) string {
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.ElementNode {
			switch cur.Data {
			case "script", "style", "svg":
				return
			case "img":
				if alt := imgAlt(cur); isEquationImage(alt) {
					b.WriteString(alt)
					b.WriteString(" ")
				}
			case "h1", "h2", "h3", "h4", "h5", "h6", "p", "div", "section", "table", "tr", "ul", "ol", "li", "blockquote", "figure":
				b.WriteString("\n")
			case "br":
				b.WriteString("\n")
			}
		}
		if cur.Type == xhtml.TextNode {
			b.WriteString(cur.Data)
			b.WriteString(" ")
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if cur.Type == xhtml.ElementNode {
			switch cur.Data {
			case "h1", "h2", "h3", "h4", "h5", "h6", "p", "div", "section", "table", "tr", "ul", "ol", "li", "blockquote", "figure":
				b.WriteString("\n")
			}
		}
	}
	walk(n)
	return b.String()
}

// NormalizeText collapses each line's whitespace (including HTML entities left
// over from a fallback path that did not go through the HTML parser, and
// non-breaking spaces WordPress content carries) down to single spaces,
// drops lines left empty by that collapse, and joins what remains with a
// blank line between paragraphs.
func NormalizeText(s string) string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.Join(strings.Fields(html.UnescapeString(line)), " ")
		if line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n\n")
}

// collectImages gathers every ordinary image in the tree, deduplicated by
// src, in document order. An equation image is deliberately excluded: its
// content already reached the text via textOf.
func collectImages(n *xhtml.Node) []Image {
	seen := map[string]bool{}
	var images []Image
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.ElementNode && cur.Data == "img" {
			var img Image
			for _, a := range cur.Attr {
				switch a.Key {
				case "src":
					img.Src = a.Val
				case "alt":
					img.Alt = a.Val
				}
			}
			if !isEquationImage(img.Alt) && img.Src != "" && !seen[img.Src] {
				seen[img.Src] = true
				images = append(images, img)
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return images
}

// CleanHTMLTitle strips markup from a title, decoding entities along the
// way. It is the one place a title is decoded: a title can carry real markup
// (WordPress allows emphasis in a post title), and its own display text can
// contain entity-like syntax (a wire value of "Rock &amp;amp; Roll" is a book
// called "Rock &amp; Roll"), so decoding twice would silently eat a character.
// Callers downstream must never decode a title again.
func CleanHTMLTitle(raw string) string {
	node, err := xhtml.Parse(strings.NewReader(raw))
	if err != nil {
		return strings.Join(strings.Fields(html.UnescapeString(raw)), " ")
	}
	return strings.Join(strings.Fields(textOf(node)), " ")
}
