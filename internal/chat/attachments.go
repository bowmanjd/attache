package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

var ErrAttachmentTooLarge = errors.New("attachment exceeds maximum upload size")

func (s *Service) AttachmentMaxBytes() int64 {
	if s.cfg != nil && s.cfg.Attachments.MaxBytes > 0 {
		return s.cfg.Attachments.MaxBytes
	}
	return config.DefaultAttachmentMaxBytes
}

// SaveAttachment validates, writes raw image bytes to <state-dir>/attachments/<id>,
// and persists the unattached metadata row in SQLite.
func (s *Service) SaveAttachment(ctx context.Context, memberID, declaredContentType string, r io.Reader) (store.Attachment, error) {
	maxBytes := s.AttachmentMaxBytes()
	if maxBytes <= 0 {
		maxBytes = config.DefaultAttachmentMaxBytes
	}

	// Read up to 512 bytes first to validate non-empty image bytes before creating files on disk.
	var headerBuf [512]byte
	headN, headErr := io.ReadFull(io.LimitReader(r, maxBytes+1), headerBuf[:])
	if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
		return store.Attachment{}, headErr
	}
	if headN == 0 {
		return store.Attachment{}, fmt.Errorf("%w: image upload cannot be empty", ErrInvalidInput)
	}
	if int64(headN) > maxBytes {
		return store.Attachment{}, fmt.Errorf("%w: maximum size is %d bytes", ErrAttachmentTooLarge, maxBytes)
	}

	mimeType, ok := detectAllowedImageMIME(headerBuf[:headN], declaredContentType)
	if !ok {
		return store.Attachment{}, fmt.Errorf("%w: only raster image uploads are supported", ErrInvalidInput)
	}

	attDir := s.cfg.AttachmentsDir()
	if err := os.MkdirAll(attDir, 0o750); err != nil {
		return store.Attachment{}, fmt.Errorf("create attachments dir: %w", err)
	}

	tmp, err := os.CreateTemp(attDir, ".upload-*.tmp")
	if err != nil {
		return store.Attachment{}, fmt.Errorf("create temp attachment: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if _, err := tmp.Write(headerBuf[:headN]); err != nil {
		cleanupTmp()
		return store.Attachment{}, fmt.Errorf("write attachment header: %w", err)
	}

	remainingLimit := maxBytes - int64(headN) + 1
	writtenRest, err := io.Copy(tmp, io.LimitReader(r, remainingLimit))
	if err != nil {
		cleanupTmp()
		return store.Attachment{}, err
	}
	totalSize := int64(headN) + writtenRest
	if totalSize > maxBytes {
		cleanupTmp()
		return store.Attachment{}, fmt.Errorf("%w: maximum size is %d bytes", ErrAttachmentTooLarge, maxBytes)
	}

	if err := tmp.Chmod(0o640); err != nil {
		cleanupTmp()
		return store.Attachment{}, fmt.Errorf("chmod attachment: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return store.Attachment{}, fmt.Errorf("close attachment: %w", err)
	}

	attID := store.NewID("att")
	finalPath := filepath.Join(attDir, attID)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return store.Attachment{}, fmt.Errorf("finalize attachment: %w", err)
	}

	att, err := s.store.CreateAttachment(ctx, store.CreateAttachmentParams{
		ID:          attID,
		UploadedBy:  memberID,
		MimeType:    mimeType,
		SizeBytes:   totalSize,
		StoragePath: finalPath,
	})
	if err != nil {
		_ = os.Remove(finalPath)
		return store.Attachment{}, err
	}
	return att, nil
}

// GetConversationAttachment verifies Participant access and confirms the attachment
// belongs to a persisted message in conversationID.
func (s *Service) GetConversationAttachment(ctx context.Context, memberID, conversationID, attachmentID string) (store.Attachment, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return store.Attachment{}, err
	}
	att, err := s.store.GetAttachment(ctx, attachmentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Attachment{}, ErrNotFound
		}
		return store.Attachment{}, err
	}
	if att.ConversationID == nil || *att.ConversationID != conversationID || att.MessageID == nil {
		return store.Attachment{}, ErrNotFound
	}
	return att, nil
}

func (s *Service) AttachmentPurgeAge() time.Duration {
	if s.cfg != nil && s.cfg.Attachments.PurgeAge.Duration > 0 {
		return s.cfg.Attachments.PurgeAge.Duration
	}
	return config.DefaultAttachmentPurgeAge
}

// PurgeOrphanAttachments deletes unattached uploads older than the configured
// purge age relative to now from both SQLite and disk.
func (s *Service) PurgeOrphanAttachments(ctx context.Context, now time.Time) (int, error) {
	cutoff := now.UTC().Add(-s.AttachmentPurgeAge())
	deleted, err := s.store.DeleteOrphanAttachments(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	for _, att := range deleted {
		if att.StoragePath != "" {
			_ = os.Remove(att.StoragePath)
		}
	}
	return len(deleted), nil
}

// StartAttachmentCleanup launches the background orphan-attachment cleanup loop
// tied to Service.Close. Passing interval <= 0 chooses a default cadence.
func (s *Service) StartAttachmentCleanup(interval time.Duration) {
	s.cleanupOnce.Do(func() {
		if interval <= 0 {
			interval = min(s.AttachmentPurgeAge()/2, time.Hour)
			if interval < 10*time.Millisecond {
				interval = 10 * time.Millisecond
			}
		}
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			_, _ = s.PurgeOrphanAttachments(s.bgCtx, time.Now().UTC())
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-s.bgCtx.Done():
					return
				case now := <-ticker.C:
					_, _ = s.PurgeOrphanAttachments(s.bgCtx, now.UTC())
				}
			}
		}()
	})
}

func detectAllowedImageMIME(head []byte, declared string) (string, bool) {
	declType := ""
	if strings.TrimSpace(declared) != "" {
		if mt, _, err := mime.ParseMediaType(declared); err == nil {
			declType = strings.ToLower(strings.TrimSpace(mt))
		}
	}
	if declType == "image/svg+xml" {
		return "", false
	}

	sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(head)))
	switch sniffed {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/x-icon":
		return sniffed, true
	}

	// ISO BMFF containers (HEIC/HEIF/AVIF) sniff as application/octet-stream in net/http.
	if len(head) >= 12 && string(head[4:8]) == "ftyp" {
		switch declType {
		case "image/avif", "image/heic", "image/heif":
			return declType, true
		}
	}

	return "", false
}
