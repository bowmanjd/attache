package web

import (
	"bytes"
	"html/template"
	"strings"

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
