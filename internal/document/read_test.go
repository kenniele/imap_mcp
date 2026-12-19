package document

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"mail-mcp/internal/domain"
)

func TestTextPagination(t *testing.T) {
	text := strings.Repeat("ж😺а", 12000)
	f := domain.AttachmentFile{Format: "text", Data: []byte(text)}
	var got strings.Builder
	for page := 1; ; page++ {
		p, err := Read(t.Context(), f, domain.AttachmentRequest{Page: page})
		if err != nil || p.Page != page || !utf8.ValidString(p.Text) || len(p.Text) > 32<<10 || p.Pages < 2 {
			t.Fatalf("invalid text page %d: %v", page, err)
		}
		got.WriteString(p.Text)
		if p.NextPage == 0 {
			if p.Pages != page {
				t.Fatal("wrong last page")
			}
			if _, err := Read(t.Context(), f, domain.AttachmentRequest{Page: page + 1}); !errors.Is(err, ErrPage) {
				t.Fatal("out-of-range page")
			}
			break
		}
		if p.NextPage != page+1 {
			t.Fatal("wrong continuation")
		}
	}
	if got.String() != text {
		t.Fatal("lost or duplicated text")
	}
}

func TestLongPhysicalPage(t *testing.T) {
	text := strings.Repeat("я", pageSize/2-1) + "финиш"
	source := Page{Page: 1, Pages: 2, Text: text}
	first, err := paginate(source, 0)
	if err != nil || first.NextPage != 0 || first.NextOffset == 0 {
		t.Fatal("missing continuation within this page")
	}
	second, err := paginate(source, first.NextOffset)
	if err != nil || second.NextPage != 2 || second.NextOffset != 0 || first.Text+second.Text != text {
		t.Fatal("wrong continuation")
	}
	if _, err := paginate(source, 1); !errors.Is(err, ErrPage) {
		t.Fatal("accepted offset within UTF-8 rune")
	}
}

func TestTextCharset(t *testing.T) {
	got, err := plainText(domain.AttachmentFile{Charset: "windows-1251", Data: []byte{207, 240, 232, 226, 229, 242}})
	if err != nil || got != "Привет" {
		t.Fatal("Russian charset conversion failed")
	}
	for _, data := range [][]byte{{0xff}, []byte("binary\x00data")} {
		if _, err := plainText(domain.AttachmentFile{Data: data}); !errors.Is(err, domain.ErrAttachmentEncoding) {
			t.Fatal("invalid text accepted")
		}
	}
}
