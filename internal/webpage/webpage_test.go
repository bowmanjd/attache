package webpage

import (
	"net/url"
	"strings"
	"testing"
)

func TestTextKeepsWhatAReaderNeeds(t *testing.T) {
	base, _ := url.Parse("https://example.org/recipes/soup")
	got, err := Text(strings.NewReader(`<!doctype html><html><head><title>Pea soup</title><style>p{color:red}</style>
<script>if (a < b) { steal("cookies") }</script></head><body>
<nav><a href="/">Home</a> <a href="#main">Skip</a> <a href="javascript:void(0)">Menu</a></nav>
<h1>Pea   soup</h1><p>Serves <b>four</b>&nbsp;&amp; costs &lt; $5.<br>See <a href="../bread?a=1&amp;b=2">the
 bread</a>.</p><ul><li>Peas</li><li><p>Stock</p></li></ul>
<pre>
for p in peas:
    cook(p)
</pre><img src="x.png" alt="A bowl"><table><tr><th>Peas</th><th>Water</th></tr><tr><td>1 cup</td><td>1 l</td></tr></table>
<div hidden><template><p>never</p></template></div></body></html>`), base)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Title: Pea soup\n\n", "Home (https://example.org/) Skip Menu", "# Pea soup\n\nServes four & costs < $5.\nSee the bread (https://example.org/bread?a=1&b=2).",
		"- Peas\n- Stock\n", "for p in peas:\n    cook(p)", "[Image: A bowl]", "Peas | Water |\n1 cup | 1 l |",
	} {
		if !strings.Contains(strings.ReplaceAll(got, "\u00a0", " "), want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, unwanted := range []string{"steal", "color", "never", "javascript", "\n\n\n"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("contains %q", unwanted)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}
