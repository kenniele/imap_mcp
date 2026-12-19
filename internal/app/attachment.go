package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"mail-mcp/internal/document"
	"mail-mcp/internal/domain"
)

func (s *Service) Attachment(ctx context.Context, q domain.AttachmentRequest) (document.Page, error) {
	var empty document.Page
	if q.Folder == "" || q.UID == 0 || q.UIDValidity == 0 || q.AttachmentID == "" || len(q.AttachmentID) > 1024 {
		return empty, errors.New("folder, uid, uid_validity and attachment_id from mail_get are required")
	}
	if _, err := Normalize(domain.SearchQuery{Folder: q.Folder}); err != nil {
		return empty, err
	}
	if q.Page < 0 || q.Offset < 0 || len(q.Sheet) > 128 || strings.ContainsAny(q.Sheet, "\x00\r\n") {
		return empty, errors.New("invalid page, offset or sheet")
	}
	if q.View != "" && q.View != "text" && q.View != "image" || q.View == "image" && q.Offset != 0 {
		return empty, errors.New("use view=text or view=image without offset")
	}
	if q.Page == 0 {
		q.Page = 1
	}

	// Limit the number of large files in flight independently of mailbox pools.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	select {
	case s.attachmentSlots <- struct{}{}:
		defer func() { <-s.attachmentSlots }()
	case <-ctx.Done():
		return empty, ctx.Err()
	}
	a, err := s.account(ctx, q.Account)
	if err != nil {
		return empty, err
	}
	file, err := s.Mail.Attachment(ctx, a, q)
	if err != nil {
		for _, known := range []error{
			domain.ErrAttachmentMissing, domain.ErrAttachmentSize, domain.ErrAttachmentEncoding,
			domain.ErrAttachmentFormat, domain.ErrAttachmentView, domain.ErrAttachmentSheet, domain.ErrAttachmentPosition,
		} {
			if errors.Is(err, known) {
				return empty, known
			}
		}
		return empty, errors.New(safeError(err))
	}
	return document.Read(ctx, file, q)
}
