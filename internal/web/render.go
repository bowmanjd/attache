package web

import (
	"bytes"
	"html/template"
	"strings"
	"unicode"
	"unicode/utf8"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/util"
)

// Renderer converts Markdown into safe HTML (raw HTML omitted by default) with
// Chroma class-based syntax highlighting.
type Renderer struct {
	md goldmark.Markdown
}

func NewRenderer() *Renderer {
	wrapper := func(w util.BufWriter, ctx highlighting.CodeBlockContext, entering bool) {
		if entering {
			_, _ = w.WriteString(`<figure class="codeblock"><header><button type="button" data-copy-code>Copy</button></header>`)
			if !ctx.Highlighted() {
				_, _ = w.WriteString(`<pre class="chroma"><code>`)
			}
			return
		}
		if !ctx.Highlighted() {
			_, _ = w.WriteString(`</code></pre>`)
		}
		_, _ = w.WriteString(`</figure>`)
	}

	md := goldmark.New(
		goldmark.WithExtensions(
			extension.GFM,
			highlighting.NewHighlighting(
				highlighting.WithFormatOptions(
					chromahtml.WithClasses(true),
				),
				highlighting.WithWrapperRenderer(wrapper),
			),
		),
	)
	return &Renderer{md: md}
}

func (r *Renderer) RenderMarkdown(src string) (template.HTML, error) {
	if strings.TrimSpace(src) == "" {
		return "", nil
	}
	var buf bytes.Buffer
	if err := r.md.Convert([]byte(src), &buf); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

// RenderMarkdownWithMentions renders safe Markdown and highlights @atty/@attache
// and Conversation Participant @mentions outside HTML tags and code blocks.
func (r *Renderer) RenderMarkdownWithMentions(src string, participants []string) (template.HTML, error) {
	rendered, err := r.RenderMarkdown(src)
	if err != nil || rendered == "" {
		return rendered, err
	}
	return highlightMentionsHTML(rendered, participants), nil
}

func highlightMentionsHTML(in template.HTML, participants []string) template.HTML {
	s := string(in)
	if !strings.ContainsRune(s, '@') {
		return in
	}

	memberSet := make(map[string]struct{}, len(participants))
	for _, p := range participants {
		if lower := strings.ToLower(strings.TrimSpace(p)); lower != "" {
			memberSet[lower] = struct{}{}
		}
	}

	var out strings.Builder
	out.Grow(len(s) + 64)

	skipDepth := 0
	i := 0
	for i < len(s) {
		if s[i] == '<' {
			end := strings.IndexByte(s[i:], '>')
			if end < 0 {
				out.WriteString(s[i:])
				break
			}
			tag := s[i : i+end+1]
			out.WriteString(tag)
			name, closing := parseHTMLTagName(tag)
			if name == "code" || name == "pre" || name == "a" || name == "mark" {
				if closing {
					if skipDepth > 0 {
						skipDepth--
					}
				} else if !strings.HasSuffix(tag, "/>") {
					skipDepth++
				}
			}
			i += end + 1
			continue
		}

		nextTag := strings.IndexByte(s[i:], '<')
		var text string
		if nextTag < 0 {
			text = s[i:]
			i = len(s)
		} else {
			text = s[i : i+nextTag]
			i += nextTag
		}

		if skipDepth > 0 || !strings.ContainsRune(text, '@') {
			out.WriteString(text)
			continue
		}
		writeHighlightedMentions(&out, text, memberSet)
	}

	return template.HTML(out.String())
}

func parseHTMLTagName(tag string) (string, bool) {
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(tag, "<"), ">"))
	if inner == "" || inner[0] == '!' || inner[0] == '?' {
		return "", false
	}
	closing := false
	if inner[0] == '/' {
		closing = true
		inner = strings.TrimSpace(inner[1:])
	}
	end := strings.IndexFunc(inner, func(r rune) bool {
		return unicode.IsSpace(r) || r == '/'
	})
	if end >= 0 {
		inner = inner[:end]
	}
	return strings.ToLower(inner), closing
}

func writeHighlightedMentions(out *strings.Builder, text string, memberSet map[string]struct{}) {
	i := 0
	for i < len(text) {
		atRel := strings.IndexByte(text[i:], '@')
		if atRel < 0 {
			out.WriteString(text[i:])
			return
		}
		at := i + atRel
		out.WriteString(text[i:at])

		// Require boundary before '@' so emails like a@bob.com are untouched.
		beforeOK := true
		if at > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:at])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '-' {
				beforeOK = false
			}
		}
		if !beforeOK {
			out.WriteByte('@')
			i = at + 1
			continue
		}

		end := at + 1
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
				end += size
			} else {
				break
			}
		}
		if end == at+1 {
			out.WriteByte('@')
			i = at + 1
			continue
		}

		handle := text[at+1 : end]
		lower := strings.ToLower(handle)
		var variant string
		if lower == "atty" || lower == "attache" {
			variant = "agent"
		} else if _, ok := memberSet[lower]; ok {
			variant = "member"
		}

		if variant != "" {
			out.WriteString(`<mark class="mention" data-variant="`)
			out.WriteString(variant)
			out.WriteString(`">@`)
			out.WriteString(handle)
			out.WriteString(`</mark>`)
		} else {
			out.WriteString(text[at:end])
		}
		i = end
	}
}
