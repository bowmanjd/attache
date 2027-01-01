// Package webpage turns an HTML page into plain text that a model can read.
package webpage

import (
	"io"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var (
	spaceAtLineEnds = regexp.MustCompile(`[ \t]*\n[ \t]*`)
	lonelyBullets   = regexp.MustCompile(`(?m)^-\s*\n\s*`)
	blankLines      = regexp.MustCompile(`\n{3,}`)
	spaces          = regexp.MustCompile(`\s+`)
)

// Text returns the readable part of an HTML page, with headings, lists and the
// addresses of links. Relative addresses are completed from base.
func Text(page io.Reader, base *url.URL) (string, error) {
	doc, err := html.Parse(page)
	if err != nil {
		return "", err
	}
	w := &writer{base: base}
	w.node(doc)
	w.flush()
	return strings.TrimSpace(blankLines.ReplaceAllString(w.out.String(), "\n\n")), nil
}

type writer struct {
	base *url.URL
	out  strings.Builder
	// text is waiting for its spacing to be tidied, which preformatted text must not be.
	text strings.Builder
}

func (w *writer) flush() {
	text := spaceAtLineEnds.ReplaceAllString(w.text.String(), "\n")
	w.out.WriteString(lonelyBullets.ReplaceAllString(text, "- "))
	w.text.Reset()
}

func (w *writer) children(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.node(c)
	}
}

func (w *writer) node(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		text := spaces.ReplaceAllString(n.Data, " ")
		if before := w.text.String(); before == "" || strings.HasSuffix(before, " ") || strings.HasSuffix(before, "\n") {
			text = strings.TrimPrefix(text, " ")
		}
		w.text.WriteString(text)
		return
	case html.DocumentNode:
		w.children(n)
		return
	case html.ElementNode:
	default:
		return
	}

	switch n.DataAtom {
	case atom.Script, atom.Style, atom.Noscript, atom.Svg, atom.Template, atom.Iframe:
	case atom.Title:
		w.text.WriteString("Title: ")
		w.children(n)
		w.text.WriteString("\n\n")
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		w.text.WriteString("\n\n" + strings.Repeat("#", int(n.Data[1]-'0')) + " ")
		w.children(n)
		w.text.WriteString("\n\n")
	case atom.A:
		start := w.text.Len()
		w.children(n)
		written := w.text.String()[min(start, w.text.Len()):]
		label := strings.TrimSpace(written)
		if target := w.address(n); label != "" && target != "" && target != label {
			if strings.TrimRight(written, " \n") == written {
				w.text.WriteString(" ")
			}
			w.text.WriteString("(" + target + ")")
		}
	case atom.Img:
		if alt := strings.TrimSpace(attr(n, "alt")); alt != "" {
			w.text.WriteString("[Image: " + alt + "] ")
		}
	case atom.Pre:
		w.text.WriteString("\n\n")
		w.flush()
		w.out.WriteString(strings.Trim(plain(n), "\n"))
		w.text.WriteString("\n\n")
	case atom.Br:
		w.text.WriteString("\n")
	case atom.Li:
		w.text.WriteString("\n- ")
		w.children(n)
	case atom.Td, atom.Th:
		w.children(n)
		w.text.WriteString(" | ")
	case atom.Tr:
		w.children(n)
		w.text.WriteString("\n")
	case atom.P, atom.Div, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Main, atom.Nav, atom.Aside,
		atom.Blockquote, atom.Ul, atom.Ol, atom.Dl, atom.Dt, atom.Dd, atom.Table, atom.Figure, atom.Form:
		w.text.WriteString("\n\n")
		w.children(n)
		w.text.WriteString("\n\n")
	default:
		w.children(n)
	}
}

// address returns where a link leads, or "" for one that stays on the page.
func (w *writer) address(n *html.Node) string {
	href := strings.TrimSpace(attr(n, "href"))
	if href == "" || strings.HasPrefix(href, "#") {
		return ""
	}
	target, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if w.base != nil {
		target = w.base.ResolveReference(target)
	}
	switch target.Scheme {
	case "http", "https", "mailto", "tel":
		return target.String()
	}
	return ""
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

func plain(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(plain(c))
	}
	return b.String()
}
