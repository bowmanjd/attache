package web_test

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/models"
)

var (
	menuButton = regexp.MustCompile(`(?s)<button type="button" popovertarget="model-menu" ([^>]*)>(.*?)</button>`)
	anyTag     = regexp.MustCompile(`<[^>]+>`)
)

func newModelMenuEnv(t *testing.T) *thinkingEnv {
	proxy := newWebMockProxy() // smart-pi is loaded.
	proxy.candidates["inkling"] = "unloaded"
	proxy.configure = func(m *config.ModelsConfig) {
		m.SharedModelID = "auto"
		for i := range m.Catalog {
			if m.Catalog[i].Kind == "shared" {
				m.Catalog[i].ModelID = ""
			}
		}
		m.Catalog[0].Label = "General Use"
		m.Catalog = append(m.Catalog, config.ModelCatalogEntry{Alias: "inkling", DisplayName: "Inkling", Kind: "shared", Hidden: true})
	}
	srv, svc, cleanup := newWebModelsTestServer(t, proxy)
	t.Cleanup(cleanup)
	return &thinkingEnv{t, srv, svc, proxy}
}

// menu returns the text of each model in the menu, with * before the current one.
func (e *thinkingEnv) menu(path string) []string {
	e.t.Helper()
	_, page := e.do(http.MethodGet, path, nil)
	var out []string
	for _, m := range menuButton.FindAllStringSubmatch(page, -1) {
		if strings.Contains(m[1], "thinking") {
			continue
		}
		text := strings.Join(strings.Fields(anyTag.ReplaceAllString(m[2], "")), " ")
		if strings.Contains(m[1], `aria-current="true"`) {
			text = "*" + text
		}
		out = append(out, text)
	}
	return out
}

func mustCatalog(t *testing.T, e *thinkingEnv) []models.CatalogModel {
	t.Helper()
	st, err := e.chat.ModelsState(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return st.Catalog
}

func wantMenu(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("menu = %q\nwant   %q", got, want)
	}
}

func TestModelMenuShowsLabelsAndFollowsTheLoadedModel(t *testing.T) {
	e := newModelMenuEnv(t)
	wantMenu(t, e.menu("/"), "*Auto Smart-no-think", "Fast", "General Use Medium", "Smart-no-think ● Loaded")
	if _, page := e.do(http.MethodGet, "/", nil); !strings.Contains(page, "<h2>Change the model for everyone</h2>") {
		t.Error("the menu does not say which models change for everyone")
	}

	e.load("medium")
	wantMenu(t, e.menu("/"), "*Auto Medium", "Fast", "General Use ● Loaded Medium", "Smart-no-think")

	created, err := e.chat.CreateConversation(t.Context(), "alice", "Menu", "web")
	if err != nil {
		t.Fatal(err)
	}
	conv := created.ID
	e.do(http.MethodPost, "/ui/conversations/"+conv+"/model", url.Values{"model": {"fast"}})
	wantMenu(t, e.menu("/c/"+conv), "Auto Medium", "*Fast", "General Use ● Loaded Medium", "Smart-no-think")
	e.do(http.MethodPost, "/ui/conversations/"+conv+"/model", url.Values{"model": {"auto"}})
	wantMenu(t, e.menu("/c/"+conv), "*Auto Medium", "Fast", "General Use ● Loaded Medium", "Smart-no-think")
}

func menuForm(rows ...[4]string) url.Values {
	form := url.Values{}
	for _, r := range rows {
		form.Set("position:"+r[0], r[1])
		form.Set("label:"+r[0], r[2])
		if r[3] != "" {
			form.Set("show:"+r[0], "true")
		}
	}
	return form
}

func TestEachMemberCanChangeTheirModelMenu(t *testing.T) {
	e := newModelMenuEnv(t)
	form := menuForm(
		[4]string{"fast", "1", "", ""},
		[4]string{"medium", "3", "", "show"}, // Moved from first to last.
		[4]string{"smart-pi", "2", "  Deep   Thought ", "show"},
		[4]string{"inkling", "3", "", "show"},
	)
	if _, body := e.do(http.MethodPost, "/ui/model-menu", form); !strings.Contains(body, "Saved.") || !strings.Contains(body, `value="Deep Thought"`) {
		t.Errorf("settings after saving:\n%s", body)
	}
	wantMenu(t, e.menu("/"), "*Auto Smart-no-think", "Deep Thought ● Loaded Smart-no-think", "Inkling", "General Use Medium")

	// The household's defaults still apply to other people.
	bob := e.chat.ModelMenu(t.Context(), "bob", mustCatalog(t, e))
	if bob[0].Alias != "fast" || !bob[0].Shown || bob[1].Alias != "medium" || bob[2].Label != "Smart-no-think" {
		t.Errorf("another person's menu changed: %+v", bob)
	}

	for _, bad := range []url.Values{
		menuForm([4]string{"nope", "1", "", "show"}),
		menuForm([4]string{"fast", "0", "", "show"}),
		menuForm([4]string{"fast", "1", strings.Repeat("x", 61), "show"}),
	} {
		if _, body := e.do(http.MethodPost, "/ui/model-menu", bad); !strings.Contains(body, `role="alert"`) {
			t.Errorf("%v was accepted", bad)
		}
	}

	e.do(http.MethodPost, "/ui/model-menu", url.Values{"reset": {"true"}, "position:fast": {"1"}})
	wantMenu(t, e.menu("/"), "*Auto Smart-no-think", "Fast", "General Use Medium", "Smart-no-think ● Loaded")
}

// Saving the page unchanged must not freeze today's defaults for that person.
func TestUnchangedModelMenuKeepsFollowingTheConfiguration(t *testing.T) {
	e := newModelMenuEnv(t)
	e.do(http.MethodPost, "/ui/model-menu", menuForm(
		[4]string{"fast", "1", "", "show"},
		[4]string{"medium", "1", "General Use", "show"},
		[4]string{"smart-pi", "2", "", "show"},
		[4]string{"inkling", "3", "", ""},
	))
	catalog := mustCatalog(t, e)
	slices.Reverse(catalog)
	for i := range catalog {
		catalog[i].Label, catalog[i].Hidden = "New "+catalog[i].Alias, false
	}
	var got []string
	for _, entry := range e.chat.ModelMenu(t.Context(), "alice", catalog) {
		if entry.Shown {
			got = append(got, entry.Label)
		}
	}
	wantMenu(t, got, "New fast", "New inkling", "New smart-pi", "New medium")
}
