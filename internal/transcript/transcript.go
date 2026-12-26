package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

// Writer maintains optional derived YAML-frontmatter Markdown transcripts on disk.
type Writer struct {
	cfg config.TranscriptsConfig
}

func New(cfg config.TranscriptsConfig) *Writer {
	return &Writer{cfg: cfg}
}

// Enabled reports whether a transcript path can be resolved for the Conversation.
func (w *Writer) Enabled(conv store.Conversation) bool {
	return w != nil && w.Path(conv) != ""
}

// Path computes the immutable <YYYY-MM-DD>_<conversation-id>.md transcript path,
// or returns "" when transcripts are not configured for the Conversation's owner.
func (w *Writer) Path(conv store.Conversation) string {
	if w == nil || conv.ID == "" || conv.Owner == "" {
		return ""
	}
	var dir string
	if conv.Owner == "household" {
		dir = strings.TrimSpace(w.cfg.HouseholdDir)
	} else {
		tmpl := strings.TrimSpace(w.cfg.MemberDirTemplate)
		if tmpl != "" {
			dir = config.ExpandMemberPath(tmpl, conv.Owner)
		}
	}
	if dir == "" {
		return ""
	}

	datePrefix := conversationDate(conv.CreatedAt)
	safeID := strings.ReplaceAll(conv.ID, string(filepath.Separator), "_")
	safeID = strings.ReplaceAll(safeID, "/", "_")
	filename := fmt.Sprintf("%s_%s.md", datePrefix, safeID)
	return filepath.Join(dir, filename)
}

// Write atomically writes or updates the Conversation's derived Markdown transcript.
func (w *Writer) Write(conv store.Conversation, msgs []store.Message) error {
	path := w.Path(conv)
	if path == "" {
		return nil
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create transcript directory %s: %w", dir, err)
	}

	member := conv.Owner
	if member == "household" {
		member = "shared"
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("member: " + formatYAMLScalar(member) + "\n")
	b.WriteString("domain: home\n")
	b.WriteString("source: attache\n")
	b.WriteString("conversation_id: " + formatYAMLScalar(conv.ID) + "\n")
	b.WriteString("title: " + formatYAMLScalar(conv.Title) + "\n")
	b.WriteString("participants: " + formatYAMLList(conv.Participants) + "\n")
	b.WriteString("created_at: " + formatYAMLScalar(conv.CreatedAt) + "\n")
	b.WriteString("updated_at: " + formatYAMLScalar(conv.UpdatedAt) + "\n")
	b.WriteString("---\n")

	if strings.TrimSpace(conv.Title) != "" {
		b.WriteString("\n# " + strings.ReplaceAll(conv.Title, "\n", " ") + "\n")
	}

	for _, m := range msgs {
		b.WriteString(fmt.Sprintf("\n## %s (%s)\n\n", m.SenderDisplayName, m.CreatedAt))
		body := strings.TrimRight(m.BodyMarkdown, "\n")
		b.WriteString(body)
		b.WriteString("\n")
	}

	tmp, err := os.CreateTemp(dir, ".attache-transcript-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp transcript: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp transcript: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp transcript: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp transcript: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename transcript into place: %w", err)
	}
	return nil
}

// Delete removes the Conversation's derived Markdown transcript file if it exists.
func (w *Writer) Delete(conv store.Conversation) error {
	path := w.Path(conv)
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove transcript %s: %w", path, err)
	}
	return nil
}

func conversationDate(createdAt string) string {
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		return t.UTC().Format("2006-01-02")
	}
	if len(createdAt) >= 10 {
		return createdAt[:10]
	}
	return time.Now().UTC().Format("2006-01-02")
}

func formatYAMLList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, formatYAMLScalar(item))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func formatYAMLScalar(s string) string {
	if s == "" {
		return `""`
	}
	needsQuote := strings.TrimSpace(s) != s ||
		strings.Contains(s, ": ") ||
		strings.HasSuffix(s, ":") ||
		strings.ContainsAny(s, "\n\r\t#\"'{}[]&*!|>?@`,") ||
		strings.HasPrefix(s, "-") ||
		s == "true" || s == "false" || s == "null" || s == "~"
	if !needsQuote {
		return s
	}
	escaped := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"\n", `\n`,
		"\r", `\r`,
		"\t", `\t`,
	).Replace(s)
	return `"` + escaped + `"`
}
