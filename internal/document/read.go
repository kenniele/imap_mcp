// Package document renders a bounded, explicitly requested attachment page.
package document

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"mail-mcp/internal/domain"
	"mail-mcp/internal/office"

	"github.com/emersion/go-message/charset"
)

type Page struct {
	domain.Attachment
	Page       int      `json:"page"`
	Pages      int      `json:"pages"`
	NextPage   int      `json:"next_page,omitempty"`
	NextOffset int      `json:"next_offset,omitempty"`
	Sheet      string   `json:"sheet,omitempty"`
	Sheets     []string `json:"sheets,omitempty"`
	Text       string   `json:"text,omitempty"`
	Warning    string   `json:"warning,omitempty"`
	Image      []byte   `json:"-"`
}

const pageSize = 32 << 10

var (
	ErrPage    = errors.New("attachment page or offset out of range")
	errInvalid = errors.New("invalid, encrypted or unreadable document")
	errLimit   = errors.New("document exceeds processing limits")
)

func Read(ctx context.Context, f domain.AttachmentFile, q domain.AttachmentRequest) (Page, error) {
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	if q.Page < 1 || q.Offset < 0 {
		return Page{}, ErrPage
	}
	out := Page{Attachment: f.Attachment, Page: q.Page}
	var err error
	switch f.Format {
	case "text":
		out.Text, err = plainText(f)
	case "docx", "pptx", "xlsx":
		page := 1
		if f.Format == "pptx" {
			page = q.Page
		}
		doc, e := office.Extract(ctx, f.Data, f.Format, q.Sheet, page)
		if e != nil {
			return Page{}, e
		}
		out.Sheet, out.Sheets, out.Text, out.Pages = doc.Sheet, doc.Sheets, doc.Text, doc.Pages
	case "pdf":
		err = readPDF(ctx, f.Data, q.View, &out)
	case "image":
		if q.Page != 1 {
			return Page{}, ErrPage
		}
		out.Pages = 1
		out.Image, err = preview(ctx, f.Data)
	default:
		return Page{}, domain.ErrAttachmentFormat
	}
	if err != nil {
		return Page{}, err
	}
	if ctx.Err() != nil {
		return Page{}, ctx.Err()
	}
	return paginate(out, q.Offset)
}

func paginate(out Page, offset int) (Page, error) {
	if out.Pages == 0 {
		// Flowing text has no reliable physical pages. Split at UTF-8 boundaries.
		if offset != 0 {
			return Page{}, ErrPage
		}
		remaining := out.Text
		for {
			n := pageEnd(remaining)
			out.Pages++
			if out.Pages == out.Page {
				out.Text = remaining[:n]
			}
			remaining = remaining[n:]
			if len(remaining) == 0 {
				break
			}
		}
		if out.Page > out.Pages {
			return Page{}, ErrPage
		}
	} else if offset != 0 || len(out.Text) > pageSize {
		if offset >= len(out.Text) || !utf8.RuneStart(out.Text[offset]) {
			return Page{}, ErrPage
		}
		rest := out.Text[offset:]
		n := pageEnd(rest)
		out.Text = rest[:n]
		if n < len(rest) {
			out.NextOffset = offset + n
		}
	}
	if out.Page < out.Pages && out.NextOffset == 0 {
		out.NextPage = out.Page + 1
	}
	// Avoid holding the full document while a client consumes this page.
	out.Text = strings.Clone(out.Text)
	return out, nil
}

func pageEnd(s string) int {
	n := min(pageSize, len(s))
	for n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

func plainText(f domain.AttachmentFile) (string, error) {
	data := f.Data
	if f.Charset != "" && !strings.EqualFold(f.Charset, "utf-8") {
		r, err := charset.Reader(f.Charset, bytes.NewReader(data))
		if err != nil {
			return "", domain.ErrAttachmentEncoding
		}
		const maxText = 48 << 20
		data, err = io.ReadAll(io.LimitReader(r, maxText+1))
		if err != nil {
			return "", domain.ErrAttachmentEncoding
		}
		if len(data) > maxText {
			return "", errLimit
		}
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", domain.ErrAttachmentEncoding
	}
	return strings.TrimPrefix(string(data), "\uFEFF"), nil
}
