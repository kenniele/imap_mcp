package office

import (
	"context"
	"encoding/xml"
	"strconv"
	"strings"
)

func (files parts) sheet(ctx context.Context, requested string) (Result, error) {
	targets, err := files.resolve(ctx, "xl", "workbook", "worksheets")
	if err != nil {
		return Result{}, err
	}
	var out Result
	var name string
	err = files.scan(ctx, "xl/workbook.xml", "workbook", func(token xml.Token, parent string) error {
		t, ok := token.(xml.StartElement)
		if !ok || t.Name.Local != "sheet" || parent != "sheets" {
			return nil
		}
		label := attr(t, "name")
		if label == "" {
			return errInvalid
		}
		if len(label) > 128 || len(out.Sheets) >= 256 {
			return ErrLimit
		}
		if requested == label || (requested == "" && len(out.Sheets) == 0) {
			name = targets[attr(t, "id")]
			out.Sheet = label
		}
		out.Sheets = append(out.Sheets, label)
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	if out.Sheet == "" {
		return Result{}, ErrSheet
	}
	shared, err := files.sharedStrings(ctx)
	if err != nil {
		return Result{}, err
	}
	out.Text, err = files.rows(ctx, name, shared)
	return out, err
}

func (files parts) sharedStrings(ctx context.Context) ([]string, error) {
	const part = "xl/sharedStrings.xml"
	if files[part] == nil {
		return nil, nil
	}
	var list []string
	var item strings.Builder
	left := maxText
	err := files.scan(ctx, part, "sst", func(token xml.Token, parent string) error {
		switch t := token.(type) {
		case xml.CharData:
			if parent == "t" {
				left -= len(t)
				if left < 0 {
					return ErrLimit
				}
				item.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "si" {
				if len(list) >= 500_000 {
					return ErrLimit
				}
				list = append(list, item.String())
				item.Reset()
			}
		}
		return nil
	})
	return list, err
}

var escapeCell = strings.NewReplacer("\\", `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`)

// Preserve sparse coordinates as TSV. Only cached values and literal text are
// read. No formula, style, macro or external reference is interpreted.
func (files parts) rows(ctx context.Context, name string, shared []string) (string, error) {
	var out, cell strings.Builder
	var kind string
	var row, col int
	err := files.scan(ctx, name, "worksheet", func(token xml.Token, parent string) error {
		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				if parent != "sheetData" {
					return errInvalid
				}
				next := row + 1
				if r := attr(t, "r"); r != "" {
					n, err := strconv.Atoi(r)
					if err != nil || n < next || n > 1_048_576 {
						return errInvalid
					}
					next = n
				}
				out.WriteString(strings.Repeat("\n", next-max(1, row)))
				row, col = next, 0
			case "c":
				if parent != "row" {
					return errInvalid
				}
				next := col + 1
				if ref := attr(t, "r"); ref != "" {
					n, err := column(ref, row)
					if err != nil || n < next {
						return errInvalid
					}
					next = n
				}
				out.WriteString(strings.Repeat("\t", next-max(1, col)))
				col = next
				kind = attr(t, "t")
				cell.Reset()
			}
		case xml.CharData:
			if parent == "v" || (kind == "inlineStr" && parent == "t") {
				if cell.Len()+len(t) > 1<<20 {
					return ErrLimit
				}
				cell.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "c" {
				value := cell.String()
				if kind == "s" && value != "" {
					index, err := strconv.Atoi(value)
					if err != nil || index < 0 || index >= len(shared) {
						return errInvalid
					}
					value = shared[index]
				}
				value = escapeCell.Replace(value)
				if len(value) > maxText-out.Len() {
					return ErrLimit
				}
				out.WriteString(value)
			}
		}
		if out.Len() > maxText {
			return ErrLimit
		}
		return nil
	})
	return out.String(), err
}

// column parses an A1 reference and checks it against Excel's XFD limit.
func column(ref string, row int) (int, error) {
	n := 0
	for len(ref) > 0 && ref[0] >= 'A' && ref[0] <= 'Z' {
		n = n*26 + int(ref[0]-'A') + 1
		if n > 16_384 {
			return 0, errInvalid
		}
		ref = ref[1:]
	}
	if n == 0 || ref != strconv.Itoa(row) {
		return 0, errInvalid
	}
	return n, nil
}
