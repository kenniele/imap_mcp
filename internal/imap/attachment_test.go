package imap

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mail-mcp/internal/domain"
	"mail-mcp/internal/testutil"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

func TestAttachmentLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("large file boundary")
	}
	for _, n := range []int{domain.MaxAttachmentSize, domain.MaxAttachmentSize + 1} {
		input := bytes.Repeat([]byte("A"), n)
		encoded := base64.StdEncoding.EncodeToString(input)
		got, err := decodeAttachment(strings.NewReader(encoded), "BASE64")
		if n == domain.MaxAttachmentSize {
			if err != nil || !bytes.Equal(got, input) {
				t.Fatalf("at decoded limit: %v", err)
			}
		} else if !errors.Is(err, domain.ErrAttachmentSize) || got != nil {
			t.Fatal("oversized decoded attachment accepted")
		}
	}
	for _, enc := range []string{"7bit", "base64", "quoted-printable"} {
		limit, err := transferLimit(enc)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fetchAttachment(t.Context(), nil, 1, nil, &imaplib.BodyStructureSinglePart{Encoding: enc, Size: uint32(limit + 1)})
		if !errors.Is(err, domain.ErrAttachmentSize) {
			t.Fatal("oversized transfer not rejected before fetch")
		}
	}
}

func TestSinglePartAttachment(t *testing.T) {
	f := testutil.NewIMAP(t)
	var reads atomic.Int32
	f.OnBodySection = func(s *imaplib.FetchItemBodySection) {
		if s.Specifier != imaplib.PartSpecifierHeader {
			reads.Add(1)
		}
	}
	raw := "Subject: Test\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=windows-1251; name=file.txt\r\nContent-Disposition: inline; filename=file.txt\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n=CF=F0=E8=E2=E5=F2"
	a, u := f.Account(t, "work", nil)
	const folder = "Archive:sub"
	if err := u.Create(folder, nil); err != nil {
		t.Fatal(err)
	}
	f.AppendFolder(t, u, folder, raw)
	pool := NewPool(f.Cipher, f.Roots)
	defer pool.Close()
	p := &Provider{Pool: pool}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mail, err := p.Get(ctx, a, folder, 1, 0, true)
	if err != nil || mail.Text != "" || len(mail.Attachments) != 1 || reads.Load() != 0 {
		t.Fatalf("inline attachment read as body: %v", err)
	}
	q := domain.AttachmentRequest{UID: 1, UIDValidity: mail.UIDValidity, Folder: folder, AttachmentID: mail.Attachments[0].ID}
	file, err := p.Attachment(ctx, a, q)
	if err != nil || file.Charset != "windows-1251" || !bytes.Equal(file.Data, []byte{207, 240, 232, 226, 229, 242}) || reads.Load() != 1 {
		t.Fatalf("wrong single-part attachment: %v", err)
	}
}

func TestNamedTextNeverSelectedAsBody(t *testing.T) {
	leaf := func() *imaplib.BodyStructureSinglePart {
		return &imaplib.BodyStructureSinglePart{Type: "text", Subtype: "plain"}
	}
	inline := func(params map[string]string) *imaplib.BodyStructureDisposition {
		return &imaplib.BodyStructureDisposition{Value: "inline", Params: params}
	}
	encoded := leaf()
	encoded.Extended = &imaplib.BodyStructureSinglePartExt{Disposition: inline(map[string]string{"filename*": "UTF-8''%D1%8F.txt"})}
	split := leaf()
	split.Params = map[string]string{"name*0*": "UTF-8''first%20", "name*1*": "file.txt"}
	container := &imaplib.BodyStructureMultiPart{Subtype: "mixed", Children: []imaplib.BodyStructure{leaf()}, Extended: &imaplib.BodyStructureMultiPartExt{Disposition: inline(map[string]string{"filename": "group"})}}
	root := &imaplib.BodyStructureMultiPart{Subtype: "mixed", Children: []imaplib.BodyStructure{encoded, split, container, leaf()}}
	texts, files := bodyParts(root, "test")
	if len(texts) != 1 || partPath(texts[0].path) != "4" || len(files) != 3 {
		t.Fatalf("got %d body parts and %d attachments", len(texts), len(files))
	}
	for i, want := range []string{"я.txt", "first file.txt", "group"} {
		if files[i].Filename != want {
			t.Errorf("wrong filename for part %d", i+1)
		}
	}
}

func TestInlineTextHeader(t *testing.T) {
	for _, h := range []string{
		"Content-Type: text/plain; name=notes.txt",
		"Content-Type: text/plain\r\nContent-Disposition: attachment",
		"Content-Disposition: inline; filename*=utf-8''file.txt",
		"Content-Type: application/octet-stream",
	} {
		if inlineTextHeader([]byte(h + "\r\n\r\n")) {
			t.Fatal("unsafe payload fetch")
		}
	}
	if !inlineTextHeader([]byte("Content-Type: text/plain; charset=utf-8\r\nContent-Disposition: inline\r\n\r\n")) {
		t.Fatal("inline body rejected")
	}
}

func TestIndentedBase64(t *testing.T) {
	got, err := decodeAttachment(strings.NewReader("YWJj\r\n \tZGVm\r\n"), "base64")
	if err != nil || string(got) != "abcdef" {
		t.Fatal("MIME continuation whitespace prevented decoding")
	}
}

func TestMalformedTransfer(t *testing.T) {
	for _, enc := range []string{"base64", "unknown"} {
		b, err := decodeAttachment(strings.NewReader("private!!!"), enc)
		if b != nil || !errors.Is(err, domain.ErrAttachmentEncoding) {
			t.Fatal("expected safe decoding error")
		}
	}
}

func TestAttachmentTransferSize(t *testing.T) {
	// Serve a complete base64 literal while varying only the size advertised
	// by BODYSTRUCTURE. A shorter partial fetch must not become a valid prefix.
	for _, tc := range []struct {
		name     string
		reported uint32
	}{
		{"exact", 20},
		{"overreported", 22},
		{"underreported", 7},
		{"unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := testutil.NewIMAP(t)
			account, _ := f.Account(t, "study", []string{testutil.Multipart})
			pool := NewPool(f.Cipher, f.Roots)
			defer pool.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c, err := pool.Acquire(ctx, account)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Invalidate(account, c)
			if _, err := selectFolder(ctx, c, "INBOX", 0); err != nil {
				t.Fatal(err)
			}
			section := &imaplib.FetchItemBodySection{Peek: true, Part: []int{2}}
			part := &imaplib.BodyStructureSinglePart{Size: tc.reported, Encoding: "BASE64"}
			data, err := fetchAttachment(ctx, c, 1, section, part)
			if err != nil || string(data) != "binary-secret" {
				t.Fatalf("incomplete attachment, decoded bytes=%d encoding error=%t", len(data), errors.Is(err, domain.ErrAttachmentEncoding))
			}
		})
	}
}

func TestAttachmentRejectsOversizeLiteral(t *testing.T) {
	client, server := net.Pipe()
	deadline := time.Now().Add(3 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	c := &connection{client: imapclient.New(client, nil), conn: client}
	defer c.close()
	defer server.Close()
	go func() {
		defer server.Close()
		_, _ = fmt.Fprint(server, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		line, _ := bufio.NewReader(server).ReadString('\n')
		if strings.Contains(line, "UID FETCH 1 ") && strings.Contains(line, "BODY.PEEK[2]") {
			// The server announces an oversized response and sends no payload.
			_, _ = fmt.Fprintf(server, "* 1 FETCH (UID 1 BODY[2]<0> {%d}\r\n", domain.MaxAttachmentSize+1)
			_, _ = io.Copy(io.Discard, server)
		}
	}()
	if err := c.client.WaitGreeting(); err != nil {
		t.Fatal(err)
	}
	section := &imaplib.FetchItemBodySection{Peek: true, Part: []int{2}}
	part := &imaplib.BodyStructureSinglePart{Size: 64, Encoding: "binary"}
	data, err := fetchAttachment(t.Context(), c, 1, section, part)
	if data != nil || !errors.Is(err, domain.ErrAttachmentSize) {
		t.Fatalf("expected size rejection, got %v", err)
	}
}
