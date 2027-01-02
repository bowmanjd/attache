package chat_test

import (
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

func TestRenameFormerModelsMovesSavedChoices(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{Owner: "alice", Title: "Test", Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	old := "fast"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.UpdateConversationModel(ctx, conv.ID, &old, true, "low", old))
	must(st.SetLastThinkingLevel(ctx, "alice", old, "high"))
	must(st.SetLastThinkingLevel(ctx, "bob", old, "high"))
	must(st.SetLastThinkingLevel(ctx, "bob", "lfm3", "low")) // Newer than the rename, so it wins.
	must(st.SetModelMenu(ctx, "alice", map[string]store.ModelMenuPreference{old: {Label: "Tiny"}}))

	catalog := []config.ModelCatalogEntry{{Alias: "lfm3", FormerAliases: []string{old}}}
	for range 2 { // Every start runs this.
		must(chat.RenameFormerModels(ctx, st, catalog))
	}

	conv, err = st.GetConversation(ctx, conv.ID)
	must(err)
	if *conv.ModelOverride != "lfm3" || *conv.ThinkingModel != "lfm3" || conv.ThinkingLevel != "low" {
		t.Errorf("conversation uses %q, thinking %s for %q", *conv.ModelOverride, conv.ThinkingLevel, *conv.ThinkingModel)
	}
	for member, want := range map[string]string{"alice": "high", "bob": "low"} {
		prefs, err := st.GetThinkingPreferences(ctx, member)
		must(err)
		if len(prefs) != 1 || prefs["lfm3"].LastUsed != want {
			t.Errorf("%s's thinking levels = %v, want %s for lfm3 only", member, prefs, want)
		}
	}
	menu, err := st.GetModelMenu(ctx, "alice")
	must(err)
	if len(menu) != 1 || menu["lfm3"].Label != "Tiny" {
		t.Errorf("menu = %v", menu)
	}

	if err := chat.RenameFormerModels(ctx, st, append(catalog, config.ModelCatalogEntry{Alias: "FAST"})); err == nil {
		t.Error("a former alias that another model still uses was accepted")
	}
}
