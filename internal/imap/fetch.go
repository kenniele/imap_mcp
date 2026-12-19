package imap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/mail"
	"regexp"
	"strconv"
	"strings"

	"mail-mcp/internal/domain"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
)

func fetchMetadata(ctx context.Context, c *connection, uids []imaplib.UID) ([]*imapclient.FetchMessageBuffer, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	msgs, err := step(ctx, "uid_fetch_metadata", func() ([]*imapclient.FetchMessageBuffer, error) {
		return c.client.Fetch(imaplib.UIDSetNum(uids...), &imaplib.FetchOptions{UID: true, Envelope: true, Flags: true, InternalDate: true, RFC822Size: true, BodyStructure: &imaplib.FetchItemBodyStructure{Extended: true}}).Collect()
	}, "requested_count", len(uids))
	if err != nil {
		return nil, err
	}
	return msgs, nil
}
func mailID(alias, folder string, uid imaplib.UID) string {
	return fmt.Sprintf("%s:%s:%d", alias, folder, uid)
}

func summary(a domain.Account, folder string, validity uint32, buf *imapclient.FetchMessageBuffer) domain.Message {
	m := domain.Message{Account: a.Alias, ID: mailID(a.Alias, folder, buf.UID), Folder: folder, UID: uint32(buf.UID), UIDValidity: validity, From: []domain.Address{}, To: []domain.Address{}, Date: buf.InternalDate}
	if e := buf.Envelope; e != nil {
		m.Subject = e.Subject
		m.MessageID = messageID(e.MessageID)
		m.From = addresses(e.From)
		m.To = addresses(e.To)
		m.CC = addresses(e.Cc)
		if !e.Date.IsZero() {
			m.Date = e.Date
		}
	}
	for _, f := range buf.Flags {
		if f == imaplib.FlagSeen {
			m.Seen = true
		}
	}
	_, atts := bodyParts(buf.BodyStructure, m.ID)
	m.HasAttachments = len(atts) > 0
	return m
}
func messageID(s string) string {
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "<") {
		return s
	}
	return "<" + s + ">"
}
func addresses(in []imaplib.Address) []domain.Address {
	out := []domain.Address{}
	for _, a := range in {
		if email := a.Addr(); email != "" {
			out = append(out, domain.Address{Name: a.Name, Email: email})
		}
	}
	return out
}

type textPart struct {
	path  []int
	media string
	size  uint32
}

type attachmentPart struct {
	domain.Attachment
	path   []int
	single *imaplib.BodyStructureSinglePart
}

// Some IMAP servers return raw RFC 2231 parameters instead of decoding
// filename* or name*0*/name*1*. Even a broken filename marks a file.
func fileParam(params map[string]string, key string) (string, bool) {
	if name, ok := params[key]; ok && name != "" {
		return name, true
	}
	for k := range params {
		if strings.HasPrefix(k, key+"*") {
			_, decoded, _ := mime.ParseMediaType(mime.FormatMediaType("inline", params))
			return decoded[key], true
		}
	}
	return "", false
}

func bodyParts(bs imaplib.BodyStructure, id string) ([]textPart, []attachmentPart) {
	parts := []textPart{}
	atts := []attachmentPart{}
	if bs == nil {
		return parts, atts
	}
	decoder := mime.WordDecoder{CharsetReader: charset.Reader}
	bs.Walk(func(path []int, bs imaplib.BodyStructure) bool {
		disposition := bs.Disposition()
		var filename string
		var attached, named bool
		if disposition != nil {
			filename, named = fileParam(disposition.Params, "filename")
			attached = strings.EqualFold(disposition.Value, "attachment")
		}
		single, ok := bs.(*imaplib.BodyStructureSinglePart)
		if ok {
			if !named {
				filename, named = fileParam(single.Params, "name")
			}
		} else {
			// A bare NAME on the root multipart describes the whole message.
			if multi, ok := bs.(*imaplib.BodyStructureMultiPart); ok && multi.Extended != nil && !named && (len(path) > 0 || disposition != nil) {
				filename, named = fileParam(multi.Extended.Params, "name")
			}
			if !attached && !named {
				return true
			}
		}
		if decoded, err := decoder.DecodeHeader(filename); err == nil {
			filename = decoded
		}
		media := bs.MediaType()
		if attached || named || (media != "text/plain" && media != "text/html") {
			att := domain.Attachment{Filename: filename, ContentType: media, ID: id + ":" + partPath(path)}
			if single != nil {
				att.Size = single.Size
			}
			atts = append(atts, attachmentPart{Attachment: att, path: append([]int(nil), path...), single: single})
			return false
		}
		parts = append(parts, textPart{append([]int(nil), path...), media, single.Size})
		return false
	})
	return parts, atts
}

// Check the MIME header already fetched for previews and body text before
// requesting any payload, in case BODYSTRUCTURE omitted file parameters.
func inlineTextHeader(h []byte) bool {
	if len(h) >= 16*1024 && !bytes.HasSuffix(h, []byte("\r\n\r\n")) {
		return false
	}
	msg, err := mail.ReadMessage(bytes.NewReader(h))
	if err != nil {
		return false
	}
	for _, field := range []string{"Content-Type", "Content-Disposition"} {
		for _, raw := range msg.Header[field] {
			media, params, err := mime.ParseMediaType(raw)
			if err != nil || params["filename"] != "" || params["name"] != "" {
				return false
			}
			if field == "Content-Disposition" && media != "inline" {
				return false
			}
			if field == "Content-Type" && media != "text/plain" && media != "text/html" {
				return false
			}
		}
	}
	return true
}

func partPath(path []int) string {
	p := []string{}
	for _, v := range path {
		p = append(p, strconv.Itoa(v))
	}
	return strings.Join(p, ".")
}
func (p *Provider) Get(ctx context.Context, a domain.Account, folder string, uid, validity uint32, attachments bool) (out domain.Content, err error) {
	err = p.with(ctx, a, "get", func(ctx context.Context, c *connection) error {
		selected, e := selectFolder(ctx, c, folder, validity)
		if e != nil {
			return e
		}
		out, e = getContent(ctx, c, a, folder, uid, selected.UIDValidity, attachments)
		return e
	})
	return out, err
}
func getContent(ctx context.Context, c *connection, a domain.Account, folder string, uid, validity uint32, attachments bool) (domain.Content, error) {
	bufs, err := fetchMetadata(ctx, c, []imaplib.UID{imaplib.UID(uid)})
	if err != nil {
		return domain.Content{}, err
	}
	if len(bufs) != 1 {
		return domain.Content{}, errors.New("message not found")
	}
	buf := bufs[0]
	out := domain.Content{Message: summary(a, folder, validity, buf), Attachments: []domain.Attachment{}}
	parts, atts := bodyParts(buf.BodyStructure, out.ID)
	if attachments {
		for _, att := range atts {
			out.Attachments = append(out.Attachments, att.Attachment)
		}
	}
	header, err := fetchSection(ctx, c, uid, &imaplib.FetchItemBodySection{Specifier: imaplib.PartSpecifierHeader, Peek: true, Partial: &imaplib.SectionPartial{Size: 64 * 1024}})
	if err != nil {
		return out, err
	}
	out.InReplyTo, out.References = parseReferences(header)
	hasPlain := false
	for _, part := range parts {
		if part.media == "text/plain" {
			hasPlain = true
		}
	}
	total := 0
	selectedParts := 0
	for _, part := range parts {
		if hasPlain && part.media != "text/plain" {
			continue
		}
		selectedParts++
		if selectedParts > 16 || total >= MaxSource {
			out.Truncated = true
			break
		}
		path := part.path
		// A non-multipart root's body uses BODY[TEXT], not BODY[1], for rev1 interoperability.
		spec := imaplib.PartSpecifierNone
		if _, single := buf.BodyStructure.(*imaplib.BodyStructureSinglePart); single {
			path = nil
			spec = imaplib.PartSpecifierText
		}
		mimeSpec := imaplib.PartSpecifierMIME
		if path == nil {
			mimeSpec = imaplib.PartSpecifierHeader
		}
		h, e := fetchSection(ctx, c, uid, &imaplib.FetchItemBodySection{Part: path, Specifier: mimeSpec, Peek: true, Partial: &imaplib.SectionPartial{Size: 16 * 1024}})
		if e != nil {
			return out, e
		}
		if !inlineTextHeader(h) {
			continue
		}
		maxEncoded := min(512*1024, (MaxSource-total-len(h)-4)/4*4)
		if maxEncoded <= 0 {
			out.Truncated = true
			break
		}
		b, e := fetchSection(ctx, c, uid, &imaplib.FetchItemBodySection{Part: path, Specifier: spec, Peek: true, Partial: &imaplib.SectionPartial{Size: int64(maxEncoded)}})
		if e != nil {
			return out, e
		}
		cut := int(part.size) > len(b)
		out.Truncated = out.Truncated || cut
		// Avoid a partial trailing quoted-printable escape. Base64 cap is a multiple of four.
		if cut && bytes.Contains(bytes.ToLower(h), []byte("quoted-printable")) {
			if n := bytes.LastIndexByte(b, '='); n >= 0 && len(b)-n <= 2 {
				b = b[:n]
			}
		}
		raw := append(append(bytes.TrimRight(h, "\r\n"), []byte("\r\n\r\n")...), b...)
		parsed, e := step(ctx, "mime_parse", func() (MIMEBody, error) { return ParseMIME(raw) }, "source_bytes", len(raw))
		if e != nil {
			return out, e
		}
		total += len(raw)
		if parsed.Text != "" {
			if out.Text != "" {
				out.Text += "\n"
			}
			out.Text += parsed.Text
		}
		if parsed.HTML != nil {
			if out.HTML == nil {
				v := *parsed.HTML
				out.HTML = &v
			} else {
				v := *out.HTML + "\n" + *parsed.HTML
				out.HTML = &v
			}
		}
		out.Truncated = out.Truncated || parsed.Truncated
	}
	var cut bool
	out.Text, cut = capUTF8(out.Text, MaxText)
	out.Truncated = out.Truncated || cut
	if out.HTML != nil && len(*out.HTML) > MaxHTML {
		out.HTML = nil
		out.Truncated = true
	}
	return out, nil
}
func fetchSection(ctx context.Context, c *connection, uid uint32, section *imaplib.FetchItemBodySection) ([]byte, error) {
	msgs, err := step(ctx, "uid_fetch_section", func() ([]*imapclient.FetchMessageBuffer, error) {
		return c.client.Fetch(imaplib.UIDSetNum(imaplib.UID(uid)), &imaplib.FetchOptions{UID: true, BodySection: []*imaplib.FetchItemBodySection{section}}).Collect()
	}, "peek", section.Peek, "section_kind", string(section.Specifier))
	if err != nil {
		return nil, err
	}
	if len(msgs) != 1 {
		return nil, errors.New("message not found")
	}
	return msgs[0].FindBodySection(section), nil
}

var referencePattern = regexp.MustCompile(`<[^<>\s]+>`)

func parseReferences(raw []byte) ([]string, []string) {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil
	}
	return referencePattern.FindAllString(message.Header.Get("In-Reply-To"), -1), referencePattern.FindAllString(message.Header.Get("References"), -1)
}

func buffersForUID(buffers []*imapclient.FetchMessageBuffer, uid imaplib.UID) *imapclient.FetchMessageBuffer {
	for _, b := range buffers {
		if b.UID == uid {
			return b
		}
	}
	return nil
}
func fetchPreview(ctx context.Context, c *connection, uid uint32, buf *imapclient.FetchMessageBuffer) (string, error) {
	if buf == nil {
		return "", nil
	}
	parts, _ := bodyParts(buf.BodyStructure, "")
	if len(parts) == 0 {
		return "", nil
	}
	chosen := parts[0]
	for _, part := range parts {
		if part.media == "text/plain" {
			chosen = part
			break
		}
	}
	path := chosen.path
	spec := imaplib.PartSpecifierNone
	mimeSpec := imaplib.PartSpecifierMIME
	if _, single := buf.BodyStructure.(*imaplib.BodyStructureSinglePart); single {
		path = nil
		spec = imaplib.PartSpecifierText
		mimeSpec = imaplib.PartSpecifierHeader
	}
	h, e := fetchSection(ctx, c, uid, &imaplib.FetchItemBodySection{Part: path, Specifier: mimeSpec, Peek: true, Partial: &imaplib.SectionPartial{Size: 16 * 1024}})
	if e != nil {
		return "", e
	}
	if !inlineTextHeader(h) {
		return "", nil
	}
	b, e := fetchSection(ctx, c, uid, &imaplib.FetchItemBodySection{Part: path, Specifier: spec, Peek: true, Partial: &imaplib.SectionPartial{Size: 4096}})
	if e != nil {
		return "", e
	}
	if chosen.size > 4096 && bytes.Contains(bytes.ToLower(h), []byte("quoted-printable")) {
		if n := bytes.LastIndexByte(b, '='); n >= 0 && len(b)-n <= 2 {
			b = b[:n]
		}
	}
	raw := append(append(bytes.TrimRight(h, "\r\n"), []byte("\r\n\r\n")...), b...)
	body, e := step(ctx, "mime_parse", func() (MIMEBody, error) { return ParseMIME(raw) }, "source_bytes", len(raw), "preview", true)
	if e != nil {
		return "", nil
	} // A malformed preview must not hide otherwise searchable headers.
	preview, _ := capUTF8(body.Text, 300)
	return preview, nil
}
