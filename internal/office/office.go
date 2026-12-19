// Package office extracts visible text from selected Office Open XML parts.
// No archive paths are opened on disk and no relationships are fetched.
package office

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"strings"
)

var (
	ErrPage    = errors.New("slide number out of range")
	ErrSheet   = errors.New("worksheet not found")
	ErrLimit   = errors.New("office document exceeds processing limits")
	errInvalid = errors.New("invalid or unsupported office document")
)

type Result struct {
	Text   string
	Sheet  string
	Sheets []string
	Pages  int
}

const (
	maxText  = 24 << 20
	maxParts = 4096
)

type parts map[string]*zip.File

// Extract reads the main Word document, one sheet (default first), or one
// slide, numbered from 1 in presentation order. Formulas are not evaluated.
func Extract(ctx context.Context, data []byte, format, sheet string, page int) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if page < 1 || (format != "pptx" && page != 1) {
		return Result{}, ErrPage
	}
	if format != "xlsx" && sheet != "" {
		return Result{}, ErrSheet
	}
	// Bound directory allocation before zip.NewReader builds its index.
	if len(data) > 20<<20 || bytes.Count(data, []byte("PK\x01\x02")) > maxParts {
		return Result{}, ErrLimit
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Result{}, errInvalid
	}
	files := make(parts)
	var left uint64 = 64 << 20
	for _, f := range z.File {
		if f.UncompressedSize64 > left {
			return Result{}, ErrLimit
		}
		left -= f.UncompressedSize64
		if len(f.Name) > 1024 {
			return Result{}, ErrLimit
		}
		if !fs.ValidPath(strings.TrimSuffix(f.Name, "/")) || strings.ContainsAny(f.Name, "\\:\x00") || files[f.Name] != nil || f.Flags&1 != 0 {
			return Result{}, errInvalid
		}
		files[f.Name] = f
	}

	var out Result
	switch format {
	case "docx":
		out.Text, err = files.text(ctx, "word/document.xml", "document")
	case "pptx":
		out, err = files.slide(ctx, page)
	case "xlsx":
		out, err = files.sheet(ctx, sheet)
	default:
		err = errInvalid
	}
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// scan streams XML to EOF to validate the ZIP checksum and document structure.
// The per-token budget also bounds allocations for a single huge malformed tag.
func (files parts) scan(ctx context.Context, name, root string, visit func(xml.Token, string) error) error {
	f := files[name]
	if f == nil {
		return errInvalid
	}
	r, err := f.Open()
	if err != nil {
		return errInvalid
	}
	defer r.Close()
	input := &io.LimitedReader{R: r}
	d := xml.NewDecoder(input)
	var stack []string
	started := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		input.N = 1 << 20
		token, err := d.Token()
		if input.N == 0 || len(stack) > 128 {
			return ErrLimit
		}
		if err == io.EOF && started && len(stack) == 0 {
			return nil
		}
		if err != nil {
			return errInvalid
		}
		parent := ""
		if len(stack) != 0 {
			parent = stack[len(stack)-1]
		}
		switch t := token.(type) {
		case xml.Directive:
			return errInvalid
		case xml.StartElement:
			if len(stack) == 0 && (started || t.Name.Local != root) {
				return errInvalid
			}
			started = true
			stack = append(stack, t.Name.Local)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			// encoding/xml exposes a leading UTF-8 BOM as character data.
			if !started {
				t = bytes.TrimPrefix(t, []byte("\uFEFF"))
			}
			if len(stack) == 0 && len(bytes.TrimSpace(t)) != 0 {
				return errInvalid
			}
		}
		if err := visit(token, parent); err != nil {
			return err
		}
	}
}

// Word and DrawingML use runs of <t> inside paragraphs.
func (files parts) text(ctx context.Context, name, root string) (string, error) {
	var out strings.Builder
	err := files.scan(ctx, name, root, func(token xml.Token, parent string) error {
		switch t := token.(type) {
		case xml.CharData:
			if parent == "t" {
				out.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "p", "br", "cr":
				out.WriteByte('\n')
			case "tab":
				out.WriteByte('\t')
			}
		}
		if out.Len() > maxText {
			return ErrLimit
		}
		return nil
	})
	return strings.TrimSuffix(out.String(), "\n"), err
}

func attr(t xml.StartElement, key string) string {
	for _, a := range t.Attr {
		// In p:sldId the plain id is numeric, r:id links the slide part.
		if a.Name.Local == key && (key != "id" || a.Name.Space != "") {
			return a.Value
		}
	}
	return ""
}

// Only allow relationships to local parts of the expected kind. A Target
// may be relative to its owner or absolute within the package.
func (files parts) resolve(ctx context.Context, dir, owner, folder string) (map[string]string, error) {
	targets := make(map[string]string)
	err := files.scan(ctx, dir+"/_rels/"+owner+".xml.rels", "Relationships", func(token xml.Token, parent string) error {
		t, ok := token.(xml.StartElement)
		if !ok || t.Name.Local != "Relationship" || parent != "Relationships" || attr(t, "TargetMode") == "External" {
			return nil
		}
		target := attr(t, "Target")
		if !strings.HasPrefix(target, "/") {
			target = "/" + dir + "/" + target
		}
		target = strings.TrimPrefix(target, "/")
		if !strings.HasPrefix(target, dir+"/"+folder+"/") || files[target] == nil {
			return nil
		}
		id := attr(t, "Id")
		if id == "" || targets[id] != "" {
			return errInvalid
		}
		if len(id) > 256 || len(targets) >= maxParts {
			return ErrLimit
		}
		targets[id] = target
		return nil
	})
	return targets, err
}

func (files parts) slide(ctx context.Context, page int) (Result, error) {
	targets, err := files.resolve(ctx, "ppt", "presentation", "slides")
	if err != nil {
		return Result{}, err
	}
	var out Result
	var name string
	err = files.scan(ctx, "ppt/presentation.xml", "presentation", func(token xml.Token, parent string) error {
		t, ok := token.(xml.StartElement)
		if ok && t.Name.Local == "sldId" && parent == "sldIdLst" {
			if out.Pages >= maxParts {
				return ErrLimit
			}
			out.Pages++
			if page == out.Pages {
				name = targets[attr(t, "id")]
			}
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	if page > out.Pages {
		return Result{}, ErrPage
	}
	out.Text, err = files.text(ctx, name, "sld")
	return out, err
}
