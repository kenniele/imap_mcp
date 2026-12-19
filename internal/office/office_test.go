package office

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
)

func archive(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	for name, content := range parts {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestWord(t *testing.T) {
	data := archive(t, map[string]string{
		"word/document.xml": "\uFEFF" + `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="urn:word"><w:body>
		<w:p><w:r><w:t>При</w:t></w:r><w:r><w:t>вет &amp; </w:t><w:tab/><w:t>текст</w:t></w:r></w:p>
		<w:p><w:r><w:instrText>ignore</w:instrText><w:t>1</w:t><w:br/><w:t>2</w:t></w:r></w:p>
		</w:body></w:document>`,
		"word/comments.xml": "<comments><t>ignored</t></comments>",
	})
	got, err := Extract(t.Context(), data, "docx", "", 1)
	if err != nil || got.Text != "Привет & \tтекст\n1\n2" {
		t.Fatalf("unexpected document result, err=%v", err)
	}
}

func TestPresentation(t *testing.T) {
	data := archive(t, map[string]string{
		"ppt/presentation.xml": `<p:presentation xmlns:p="urn:p" xmlns:r="urn:rels">
		<p:sldIdLst><p:sldId id="256" r:id="r2"/><p:sldId id="257" r:id="r1"/></p:sldIdLst>
		</p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<Relationships>
		<Relationship Id="r1" Target="slides/slide1.xml"/>
		<Relationship Id="r2" Target="/ppt/slides/slide2.xml"/>
		</Relationships>`,
		"ppt/slides/slide1.xml": "<sld><p><t>B</t></p></sld>",
		"ppt/slides/slide2.xml": "<p:sld xmlns:p='urn:p' xmlns:a='urn:a'><a:p><a:r><a:t>A</a:t></a:r></a:p></p:sld>",
	})
	for i, want := range []string{"A", "B"} {
		got, err := Extract(t.Context(), data, "pptx", "", i+1)
		if err != nil || got.Pages != 2 || got.Text != want {
			t.Fatalf("slide %d, pages=%d err=%v", i+1, got.Pages, err)
		}
	}
	if _, err := Extract(t.Context(), data, "pptx", "", 3); !errors.Is(err, ErrPage) {
		t.Fatalf("expected page error, got %v", err)
	}
}

func workbook(first string) map[string]string {
	return map[string]string{
		"xl/workbook.xml": `<workbook xmlns:r="urn:rels"><sheets>
		<sheet name="Учёба" r:id="b"/><sheet name="Other" r:id="a"/>
		</sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships>
		<Relationship Id="b" Target="/xl/worksheets/sheet2.xml"/>
		<Relationship Id="a" Target="worksheets/sheet1.xml"/>
		</Relationships>`,
		"xl/sharedStrings.xml":     `<sst><si><r><t>Рез</t></r><r><t>ультат</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row><c t="inlineStr"><is><t>OK</t></is></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml": "<worksheet><sheetData>" + first + "</sheetData></worksheet>",
	}
}

func TestWorkbook(t *testing.T) {
	data := archive(t, workbook(`<row r="1"><c r="A1" t="s"><v>0</v></c>
	<c r="C1" t="inlineStr"><is><r><t>A</t></r><r><t>B</t></r></is></c></row>
	<row r="3"><c r="B3"><f>1+2</f><v>3</v></c></row>`))
	for _, tc := range []struct{ name, requested, sheet, want string }{
		{"default", "", "Учёба", "Результат\t\tAB\n\n\t3"},
		{"by name", "Other", "Other", "OK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Extract(t.Context(), data, "xlsx", tc.requested, 1)
			if err != nil || got.Text != tc.want || got.Sheet != tc.sheet || !slices.Equal(got.Sheets, []string{"Учёба", "Other"}) {
				t.Fatalf("unexpected sheet result, err=%v", err)
			}
		})
	}
	if _, err := Extract(t.Context(), data, "xlsx", "other", 1); !errors.Is(err, ErrSheet) {
		t.Fatalf("expected sheet error, got %v", err)
	}
}

func TestRejectMalformed(t *testing.T) {
	external := workbook("")
	external["xl/_rels/workbook.xml.rels"] = `<Relationships><Relationship Id="b" TargetMode="External" Target="/xl/worksheets/sheet2.xml"/></Relationships>`

	for _, tc := range []struct {
		name, format string
		parts        map[string]string
	}{
		{"external relation", "xlsx", external},
		{"unsafe path", "docx", map[string]string{"word/document.xml": "<document/>", "../x": "x"}},
		{"unclosed", "docx", map[string]string{"word/document.xml": "<document><t>secret</t>"}},
		{"wrong root", "docx", map[string]string{"word/document.xml": "<malformed/>"}},
		{"multiple roots", "docx", map[string]string{"word/document.xml": "<document/><document/>"}},
		{"entity", "docx", map[string]string{"word/document.xml": `<!DOCTYPE abc><document/>`}},
		{"unknown string", "xlsx", workbook(`<row><c t="s"><v>99</v></c></row>`)},
		{"huge column", "xlsx", workbook(`<row><c r="ZZZZZZZZZZZ1"><v>7</v></c></row>`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Extract(t.Context(), archive(t, tc.parts), tc.format, "", 1)
			if err == nil || result.Text != "" || strings.Contains(err.Error(), "secret") {
				t.Fatal("expected sanitized error and empty result")
			}
		})
	}
}

func TestLimits(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Extract(ctx, nil, "docx", "", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	// A forged size must fail before decompression, including when a total size could overflow.
	data := archive(t, map[string]string{"word/document.xml": "<document/>"})
	index := bytes.Index(data, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(data[index+24:], 128<<20)
	if _, err := Extract(t.Context(), data, "docx", "", 1); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected archive limit, got %v", err)
	}
	huge := "<document><t>" + strings.Repeat("x", 2<<20) + "</t></document>"
	if _, err := Extract(t.Context(), archive(t, map[string]string{"word/document.xml": huge}), "docx", "", 1); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected token limit, got %v", err)
	}
	deep := "<document>" + strings.Repeat("<a>", 1024) + strings.Repeat("</a>", 1024) + "</document>"
	if _, err := Extract(t.Context(), archive(t, map[string]string{"word/document.xml": deep}), "docx", "", 1); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected depth limit, got %v", err)
	}
}

func TestCellSeparators(t *testing.T) {
	row := `<row><c t="inlineStr"><is><t>A&#10;B&#9;C</t></is></c><c><v>23</v></c></row>`
	got, err := Extract(t.Context(), archive(t, workbook(row)), "xlsx", "", 1)
	if err != nil || got.Text != "A\\nB\\tC\t23" {
		t.Fatal("cell separators changed table dimensions")
	}
}
