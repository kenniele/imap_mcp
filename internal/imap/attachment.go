package imap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"

	"mail-mcp/internal/domain"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
)

func (p *Provider) Attachment(ctx context.Context, a domain.Account, q domain.AttachmentRequest) (out domain.AttachmentFile, err error) {
	err = p.with(ctx, a, "attachment", func(ctx context.Context, c *connection) error {
		if _, e := selectFolder(ctx, c, q.Folder, q.UIDValidity); e != nil {
			return e
		}
		uid := imaplib.UID(q.UID)
		bufs, e := fetchMetadata(ctx, c, []imaplib.UID{uid})
		if e != nil {
			return e
		}
		buf := buffersForUID(bufs, uid)
		if buf == nil {
			return errors.New("message not found")
		}
		// Never interpret a caller-supplied ID as an IMAP section. Only a part
		// advertised as an attachment on this exact message can be selected.
		_, atts := bodyParts(buf.BodyStructure, mailID(a.Alias, q.Folder, uid))
		for _, att := range atts {
			if att.ID != q.AttachmentID {
				continue
			}
			if att.single == nil {
				return domain.ErrAttachmentFormat
			}
			format, e := att.FormatFor(q)
			if e != nil {
				return e
			}
			section := &imaplib.FetchItemBodySection{Peek: true, Part: att.path}
			if _, root := buf.BodyStructure.(*imaplib.BodyStructureSinglePart); root {
				section.Part = nil
				section.Specifier = imaplib.PartSpecifierText
			}
			data, e := fetchAttachment(ctx, c, uid, section, att.single)
			if e != nil {
				return e
			}
			out = domain.AttachmentFile{Attachment: att.Attachment, Format: format, Charset: att.single.Params["charset"], Data: data}
			return nil
		}
		return domain.ErrAttachmentMissing
	})
	return out, err
}

// Bound the on-wire MIME literal independently of the decoded document.
func transferLimit(encoding string) (int64, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return 30 << 20, nil // includes MIME line breaks
	case "quoted-printable":
		return 64 << 20, nil
	case "", "binary", "7bit", "8bit":
		return domain.MaxAttachmentSize, nil
	default:
		return 0, domain.ErrAttachmentEncoding
	}
}

func decodeAttachment(r io.Reader, encoding string) ([]byte, error) {
	// Use the same MIME decoder as message bodies, including indented base64
	// lines. Charset conversion belongs to the text document reader.
	var h message.Header
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Transfer-Encoding", strings.TrimSpace(encoding))
	entity, err := message.New(h, r)
	if err != nil {
		return nil, domain.ErrAttachmentEncoding
	}
	data, err := io.ReadAll(io.LimitReader(entity.Body, domain.MaxAttachmentSize+1))
	if err != nil {
		return nil, domain.ErrAttachmentEncoding
	}
	if len(data) > domain.MaxAttachmentSize {
		return nil, domain.ErrAttachmentSize
	}
	return data, nil
}

func fetchAttachment(ctx context.Context, c *connection, uid imaplib.UID, section *imaplib.FetchItemBodySection, part *imaplib.BodyStructureSinglePart) ([]byte, error) {
	limit, err := transferLimit(part.Encoding)
	if err != nil {
		return nil, err
	}
	if int64(part.Size) > limit {
		return nil, domain.ErrAttachmentSize
	}
	// BODYSTRUCTURE octets may be approximate or unknown. Request one byte
	// beyond the transfer budget so an underreported size cannot truncate a file.
	section.Partial = &imaplib.SectionPartial{Size: limit + 1}
	return step(ctx, "uid_fetch_attachment", func() ([]byte, error) {
		cmd := c.client.Fetch(imaplib.UIDSetNum(uid), &imaplib.FetchOptions{UID: true, BodySection: []*imaplib.FetchItemBodySection{section}})
		defer cmd.Close()
		var data []byte
		var found bool
		for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
			var got imaplib.UID
			var hasPart bool
			for item := msg.Next(); item != nil; item = msg.Next() {
				switch v := item.(type) {
				case imapclient.FetchItemDataUID:
					got = v.UID
				case imapclient.FetchItemDataBodySection:
					if v.Literal == nil {
						continue
					}
					if v.Literal.Size() > limit {
						// Do not drain an unexpectedly large literal on Close.
						_ = c.conn.Close()
						return nil, domain.ErrAttachmentSize
					}
					if found || !v.MatchCommand(section) {
						_ = c.conn.Close()
						return nil, domain.ErrAttachmentEncoding
					}
					if delta := v.Literal.Size() - int64(part.Size); delta != 0 {
						slog.DebugContext(ctx, "attachment size differs from BODYSTRUCTURE", append(traceAttrs(ctx), "size_delta_bytes", delta)...)
					}
					hasPart, found = true, true
					data, err = decodeAttachment(v.Literal, part.Encoding)
					if err != nil {
						_ = c.conn.Close()
						return nil, err
					}
				}
			}
			if hasPart && got != uid {
				return nil, domain.ErrAttachmentMissing
			}
		}
		if err := cmd.Close(); err != nil {
			return nil, err
		}
		if !found {
			return nil, domain.ErrAttachmentMissing
		}
		return data, nil
	}, "peek", true)
}
