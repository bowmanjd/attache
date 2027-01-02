package chat

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
)

const maxModelLabelLength = 60

// ModelMenuEntry is one model in a Member's model menu.
type ModelMenuEntry struct {
	models.CatalogModel
	// Label is the Member's own label, or else DefaultLabel.
	Label        string
	DefaultLabel string
	Shown        bool
	// Position counts from 1 within the entry's group: models that change the
	// whole household's Shared Model, and all others.
	Position int
}

func (e ModelMenuEntry) Shared() bool { return e.Kind == "shared" }

// ModelMenuChoice is what a Member entered for one model on the settings page.
type ModelMenuChoice struct {
	Model    string
	Label    string
	Shown    bool
	Position int
}

// ModelMenu lists every model in the order the Member sees, with models that only
// affect one Conversation first. It includes hidden ones, so that settings can show them.
func (s *Service) ModelMenu(ctx context.Context, memberID string, catalog []models.CatalogModel) []ModelMenuEntry {
	var prefs map[string]store.ModelMenuPreference
	if memberID != "" {
		var err error
		if prefs, err = s.store.GetModelMenu(ctx, memberID); err != nil {
			slog.Warn("could not read the model menu", "error", err)
		}
	}
	return modelMenu(catalog, prefs)
}

func modelMenu(catalog []models.CatalogModel, prefs map[string]store.ModelMenuPreference) []ModelMenuEntry {
	menu := make([]ModelMenuEntry, 0, len(catalog))
	for i, m := range catalog {
		e := ModelMenuEntry{CatalogModel: m, DefaultLabel: cmp.Or(m.Label, m.DisplayName), Shown: !m.Hidden}
		p := prefs[m.Alias]
		e.Label = cmp.Or(p.Label, e.DefaultLabel)
		if p.Shown != nil {
			e.Shown = *p.Shown
		}
		// A model added after the Member chose an order goes after the ones they placed.
		e.Position = len(catalog) + i + 1
		if p.Position != nil {
			e.Position = *p.Position
		}
		menu = append(menu, e)
	}
	slices.SortStableFunc(menu, func(a, b ModelMenuEntry) int {
		if a.Shared() != b.Shared() {
			if b.Shared() {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Position, b.Position)
	})
	numberModelMenu(menu)
	return menu
}

func numberModelMenu(menu []ModelMenuEntry) {
	for i := range menu {
		menu[i].Position = 1
		if i > 0 && menu[i].Shared() == menu[i-1].Shared() {
			menu[i].Position = menu[i-1].Position + 1
		}
	}
}

// ModelMenuSettings lists the configured models for the settings page.
func (s *Service) ModelMenuSettings(ctx context.Context, memberID string) ([]ModelMenuEntry, error) {
	st, err := s.models.Status(ctx)
	if err != nil {
		return nil, err
	}
	return s.ModelMenu(ctx, memberID, st.Catalog), nil
}

// SaveModelMenu stores only what differs from the configured menu, so that later
// changes to the configuration still reach the Member.
func (s *Service) SaveModelMenu(ctx context.Context, memberID string, choices []ModelMenuChoice) error {
	st, err := s.models.Status(ctx)
	if err != nil {
		return err
	}
	defaults := modelMenu(st.Catalog, nil)
	chosen := s.ModelMenu(ctx, memberID, st.Catalog)
	moved := map[string]int{}
	for _, c := range choices {
		i := slices.IndexFunc(chosen, func(e ModelMenuEntry) bool { return e.Alias == c.Model })
		label := strings.Join(strings.Fields(c.Label), " ")
		if i < 0 || c.Position < 1 || utf8.RuneCountInString(label) > maxModelLabelLength {
			return ErrInvalidInput
		}
		e := &chosen[i]
		e.Label, e.Shown = cmp.Or(label, e.DefaultLabel), c.Shown
		moved[e.Alias] = cmp.Compare(c.Position, e.Position)
		e.Position = c.Position
	}
	// A model moved up goes before the one that had its new position, and a model moved down after it.
	slices.SortStableFunc(chosen, func(a, b ModelMenuEntry) int {
		if a.Shared() != b.Shared() {
			return 0
		}
		return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(moved[a.Alias], moved[b.Alias]))
	})
	numberModelMenu(chosen)

	reordered := map[bool]bool{}
	for i, e := range chosen {
		if e.Alias != defaults[i].Alias {
			reordered[e.Shared()] = true
		}
	}
	prefs := map[string]store.ModelMenuPreference{}
	for _, e := range chosen {
		var p store.ModelMenuPreference
		if e.Label != e.DefaultLabel {
			p.Label = e.Label
		}
		if shown := e.Shown; shown == e.Hidden {
			p.Shown = &shown
		}
		if position := e.Position; reordered[e.Shared()] {
			p.Position = &position
		}
		prefs[e.Alias] = p
	}
	return s.store.SetModelMenu(ctx, memberID, prefs)
}

// ResetModelMenu returns a Member to the configured menu.
func (s *Service) ResetModelMenu(ctx context.Context, memberID string) error {
	saved, err := s.store.GetModelMenu(ctx, memberID)
	if err != nil {
		return err
	}
	for model := range saved {
		saved[model] = store.ModelMenuPreference{}
	}
	return s.store.SetModelMenu(ctx, memberID, saved)
}

// RenameFormerModels moves saved choices from each model's former aliases to its current one.
func RenameFormerModels(ctx context.Context, st *store.Store, catalog []config.ModelCatalogEntry) error {
	for _, entry := range catalog {
		for _, former := range entry.FormerAliases {
			if slices.ContainsFunc(catalog, func(e config.ModelCatalogEntry) bool { return strings.EqualFold(e.Alias, former) }) {
				return fmt.Errorf("models.catalog: former alias %q of %q is still the alias of a model", former, entry.Alias)
			}
			if err := st.RenameModel(ctx, former, entry.Alias); err != nil {
				return err
			}
		}
	}
	return nil
}
