package web

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/bowmanjd/attache/internal/store"
)

const householdProfile = "household"

type sidebarItem struct {
	store.Conversation
	CanAdmin bool
}

type profileOption struct {
	Label  string
	Icon   string
	URL    string
	Active bool
}

type sidebarView struct {
	Items        []sidebarItem
	ActiveID     string
	Profile      string
	ProfileLabel string
	ProfileIcon  string
	HomeURL      string
	Profiles     []profileOption
	OtherUnread  int
}

// profileForOwner returns the profile whose sidebar lists Conversations of owner.
func profileForOwner(member, owner string) string {
	if owner == householdProfile {
		return householdProfile
	}
	return member
}

func profileFromQuery(member string, q url.Values) string {
	return profileForOwner(member, strings.TrimSpace(q.Get("profile")))
}

func profileHomeURL(profile string) string {
	if profile == householdProfile {
		return "/?profile=household"
	}
	return "/"
}

func profileScopes(profile string) (own, other string) {
	if profile == householdProfile {
		return store.ScopeHousehold, store.ScopeMember
	}
	return store.ScopeMember, store.ScopeHousehold
}

func (s *Server) buildSidebar(ctx context.Context, member, profile, activeID string, opts store.ConversationListOptions) (sidebarView, error) {
	own, other := profileScopes(profile)
	opts.Scope = own
	convs, err := s.chat.ListConversations(ctx, member, opts)
	if err != nil {
		return sidebarView{}, err
	}
	otherUnread, err := s.chat.CountUnreadConversations(ctx, member, other)
	if err != nil {
		return sidebarView{}, err
	}
	v := sidebarView{
		ActiveID:    activeID,
		Profile:     profile,
		HomeURL:     profileHomeURL(profile),
		OtherUnread: otherUnread,
		Profiles: []profileOption{
			{Label: s.chat.MemberDisplayName(member), Icon: "👤", URL: "/", Active: profile != householdProfile},
			{Label: "Household", Icon: "🏠", URL: profileHomeURL(householdProfile), Active: profile == householdProfile},
		},
	}
	for _, p := range v.Profiles {
		if p.Active {
			v.ProfileLabel, v.ProfileIcon = p.Label, p.Icon
		}
	}
	for _, c := range convs {
		v.Items = append(v.Items, sidebarItem{
			Conversation: c,
			CanAdmin:     c.Owner == member || c.Owner == householdProfile,
		})
	}
	return v, nil
}

// renderSidebarPartials updates the Conversation list and the unread count of the other profile.
func (s *Server) renderSidebarPartials(ctx context.Context, member, profile, activeID string) string {
	v, err := s.buildSidebar(ctx, member, profile, activeID, store.ConversationListOptions{})
	if err != nil {
		return ""
	}
	return `<hx-partial hx-target="#sidebar-list" hx-swap="innerMorph">` + s.renderFragment("sidebar_items", v) + `</hx-partial>` +
		`<hx-partial hx-target="#other-unread" hx-swap="outerHTML">` + s.renderFragment("other_unread", v) + `</hx-partial>`
}

func (s *Server) renderFragment(name string, data any) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, name, data)
	return buf.String()
}

// pageShowing describes the page that sent an htmx request.
type pageShowing struct {
	known          bool
	conversationID string
	profile        string
}

func (s *Server) pageFromRequest(r *http.Request, member string) pageShowing {
	u, err := url.Parse(r.Header.Get("HX-Current-URL"))
	if err != nil || u.Path == "" {
		return pageShowing{profile: member}
	}
	if id, ok := strings.CutPrefix(u.Path, "/c/"); ok {
		page := pageShowing{known: true, conversationID: id, profile: member}
		if conv, err := s.chat.GetConversation(r.Context(), member, id); err == nil {
			page.profile = profileForOwner(member, conv.Owner)
		}
		return page
	}
	return pageShowing{known: true, profile: profileFromQuery(member, u.Query())}
}

// writeSidebarUpdate answers a sidebar action. The event stream updates the rest of the page.
func (s *Server) writeSidebarUpdate(w http.ResponseWriter, r *http.Request, member string) {
	page := s.pageFromRequest(r, member)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(s.renderSidebarPartials(r.Context(), member, page.profile, page.conversationID)))
}

// leavePage responds after a Conversation is gone: it leaves that Conversation's page
// for the profile's home page, or only refreshes the sidebar of any other page.
func (s *Server) leavePage(w http.ResponseWriter, r *http.Request, member, convID string, page pageShowing) {
	home := profileHomeURL(page.profile)
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, home, http.StatusSeeOther)
		return
	}
	if !page.known || page.conversationID == convID {
		w.Header().Set("HX-Redirect", home)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.writeSidebarUpdate(w, r, member)
}

func (s *Server) handleConversationDialog(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	conv, err := s.chat.GetConversation(r.Context(), member, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch r.PathValue("kind") {
	case "rename":
		s.renderTemplate(w, "dialog_rename", conv)
	case "delete":
		s.renderTemplate(w, "dialog_delete", conv)
	case "participants":
		s.renderTemplate(w, "participants_panel", s.buildParticipantsPanel(conv, member, ""))
	default:
		http.NotFound(w, r)
	}
}
