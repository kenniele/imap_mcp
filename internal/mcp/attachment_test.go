package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mail-mcp/internal/app"
	"mail-mcp/internal/domain"
	"mail-mcp/internal/imap"
	"mail-mcp/internal/observability"
	"mail-mcp/internal/testutil"

	imaplib "github.com/emersion/go-imap/v2"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func attachmentSession(t *testing.T, f *testutil.Fixture, account domain.Account) (context.Context, *sdk.ClientSession, *bytes.Buffer) {
	t.Helper()
	accounts := testStore{account}
	pool := imap.NewPool(f.Cipher, f.Roots)
	t.Cleanup(pool.Close)
	token := strings.Repeat("x", 32)
	var logs bytes.Buffer
	server := httptest.NewServer(Handler(app.New(accounts, &imap.Provider{Pool: pool}, f.Cipher), accounts, token, observability.NewMetrics(), slog.New(slog.NewJSONHandler(&logs, nil)), nil))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	client := sdk.NewClient(&sdk.Implementation{Name: "attachment-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: authorizedTransport{token, http.DefaultTransport}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return ctx, session, &logs
}

func TestAttachmentOnDemand(t *testing.T) {
	f := testutil.NewIMAP(t)
	var selected, other atomic.Int32
	f.OnBodySection = func(s *imaplib.FetchItemBodySection) {
		switch {
		case len(s.Part) == 0 && s.Specifier != imaplib.PartSpecifierHeader:
			other.Add(1) // a whole-message fetch would download both attachments
		case len(s.Part) != 0 && s.Part[0] == 2:
			other.Add(1)
		case len(s.Part) != 0 && s.Part[0] == 3:
			selected.Add(1)
		}
	}
	const secret = "Только по запросу"
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	raw := strings.Replace(testutil.Multipart, "--mixed--", "--mixed\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Disposition: attachment; filename=notes.txt\r\nContent-Transfer-Encoding: base64\r\n\r\n"+encoded+"\r\n--mixed--", 1)
	account, user := f.Account(t, "study", []string{raw})
	unseen := func() uint32 {
		status, err := user.Status("INBOX", &imaplib.StatusOptions{NumUnseen: true})
		if err != nil {
			t.Fatal(err)
		}
		return *status.NumUnseen
	}
	before := unseen()
	ctx, session, logs := attachmentSession(t, f, account)
	call := func(name string, args map[string]any) *sdk.CallToolResult {
		t.Helper()
		r, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s failed: %v", name, err)
		}
		return r
	}
	var mail domain.Content
	for _, name := range []string{"mail_recent", "mail_search", "mail_thread", "mail_get"} {
		args := map[string]any{"folder": "INBOX"}
		if name == "mail_get" || name == "mail_thread" {
			args["account"], args["uid"] = "study", 1
		}
		if name == "mail_get" {
			args["include_attachments"] = true
		}
		r := call(name, args)
		b, err := json.Marshal(r.StructuredContent)
		if err != nil || r.IsError || bytes.Contains(b, []byte(secret)) || selected.Load()+other.Load() != 0 {
			t.Fatalf("%s failed or read a file", name)
		}
		if name == "mail_get" && (json.Unmarshal(b, &mail) != nil || len(mail.Attachments) != 2 || mail.UIDValidity == 0) {
			t.Fatal("missing identifiers")
		}
	}
	args := map[string]any{"account": mail.Account, "folder": mail.Folder, "uid": mail.UID, "uid_validity": mail.UIDValidity, "attachment_id": mail.Attachments[1].ID}
	r := call("mail_attachment_get", args)
	var doc struct {
		Text string
		Page int
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil || r.IsError || json.Unmarshal(b, &doc) != nil || doc.Text != secret || doc.Page != 1 || bytes.Contains(b, []byte(encoded)) || other.Load() != 0 || selected.Load() != 1 {
		t.Fatalf("explicit request failed or downloaded extra parts: error=%t selected=%d other=%d", r.IsError, selected.Load(), other.Load())
	}
	for field, invalid := range map[string]any{"uid_validity": mail.UIDValidity + 1, "attachment_id": "study:INBOX:1:1.1", "folder": "Sent", "uid": 2, "account": "missing", "view": "unknown", "page": -1, "offset": 1, "sheet": "wrong"} {
		original := args[field]
		args[field] = invalid
		r, err = session.CallTool(ctx, &sdk.CallToolParams{Name: "mail_attachment_get", Arguments: args})
		if err == nil && !r.IsError {
			t.Fatalf("invalid %s accepted", field)
		}
		if original == nil {
			delete(args, field)
		} else {
			args[field] = original
		}
	}
	if before != unseen() || other.Load() != 0 || selected.Load() != 1 {
		t.Fatal("unexpected file fetch or flag change")
	}
	for _, part := range []string{secret, encoded, "notes.txt", "binary-secret"} {
		if strings.Contains(logs.String(), part) {
			t.Fatal("file data in logs")
		}
	}
}

func TestAttachmentViews(t *testing.T) {
	var book, picture bytes.Buffer
	w := zip.NewWriter(&book)
	for name, value := range map[string]string{
		"xl/workbook.xml":            `<workbook xmlns:r="urn:rels"><sheets><sheet name="One" r:id="r1"/><sheet name="Два" r:id="r2"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="r1" Target="worksheets/sheet1.xml"/><Relationship Id="r2" Target="worksheets/sheet2.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<worksheet><sheetData><row><c><v>233</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml":   `<worksheet><sheetData><row><c t="inlineStr"><is><t>selected sheet</t></is></c></row></sheetData></worksheet>`,
	} {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 45, 12))); err != nil {
		t.Fatal(err)
	}
	raw := func(filename, media string, b []byte) string {
		return "MIME-Version: 1.0\r\nContent-Type: " + media + "\r\nContent-Disposition: attachment; filename=" + filename + "\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(b)
	}
	f := testutil.NewIMAP(t)
	var reads atomic.Int32
	f.OnBodySection = func(s *imaplib.FetchItemBodySection) {
		if s.Specifier == imaplib.PartSpecifierText {
			reads.Add(1)
		}
	}
	account, user := f.Account(t, "work", []string{raw("report.xlsx", "application/octet-stream", book.Bytes()), raw("note.png", "image/png", picture.Bytes()), raw("old.doc", "application/msword", []byte("unsupported file"))})
	status, err := user.Status("INBOX", &imaplib.StatusOptions{UIDValidity: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, session, logs := attachmentSession(t, f, account)
	call := func(uid string, extra map[string]any) *sdk.CallToolResult {
		t.Helper()
		args := map[string]any{"account": "work", "folder": "INBOX", "uid_validity": status.UIDValidity, "uid": json.Number(uid), "attachment_id": "work:INBOX:" + uid + ":1"}
		for k, v := range extra {
			args[k] = v
		}
		r, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "mail_attachment_get", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if !call("3", nil).IsError || !call("2", nil).IsError || !call("2", map[string]any{"view": "image", "page": 2}).IsError || reads.Load() != 0 {
		t.Fatal("invalid request triggered payload fetch")
	}
	r := call("1", map[string]any{"sheet": "Два"})
	var result struct {
		Text, Sheet string
		Sheets      []string
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil || r.IsError || json.Unmarshal(b, &result) != nil || result.Sheet != "Два" || len(result.Sheets) != 2 || result.Text != "selected sheet" || reads.Load() != 1 {
		t.Fatal("XLSX sheet selection failed")
	}
	r = call("2", map[string]any{"view": "image"})
	if r.IsError || reads.Load() != 2 || len(r.Content) != 1 {
		t.Fatal("image request failed")
	}
	block, ok := r.Content[0].(*sdk.ImageContent)
	if !ok || block.MIMEType != "image/jpeg" {
		t.Fatal("missing MCP image block")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(block.Data))
	if err != nil || cfg.Width != 45 || cfg.Height != 12 {
		t.Fatal("invalid JPEG")
	}
	b, err = json.Marshal(r.StructuredContent)
	if err != nil || len(b) > 512 || strings.Contains(logs.String(), "selected sheet") || strings.Contains(logs.String(), "report.xlsx") {
		t.Fatal("attachment data leaked")
	}
}
