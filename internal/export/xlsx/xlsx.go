// Package xlsx writes minimal XLSX workbooks without any third-party
// dependency. It is a direct port of the old lib/xlsx.mjs writer: a ZIP
// container built with the standard library plus the small set of XML parts
// spreadsheet applications require (content types, relationships, workbook,
// styles and worksheets).
//
// The writer is intentionally one-way: it produces a workbook from in-memory
// rows and never reads one back. Values may be strings, integers, floats or a
// Cell (string/number plus a bold flag); a nil value emits an empty cell.
package xlsx

import (
	"archive/zip"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Cell is a single cell with an explicit bold style. Rows may contain plain
// values (string, int, int64, float64) as short-hand for non-bold cells.
type Cell struct {
	Value any
	Bold  bool
}

// Sheet is one worksheet. Name is sanitised to the Excel constraints
// (<= 31 chars, no : \ / ? * [ ]) and de-duplicated when needed.
type Sheet struct {
	Name string
	Rows [][]any
}

// style indexes must match the cellXfs order below.
const (
	styleNormal    = 0
	styleBold      = 1
	styleNumber    = 2 // #,##0
	styleHeader    = 3 // bold + light fill, used for the first row
	styleNumBold   = 4 // #,##0 + bold
	styleTextPlain = 0
)

// Write encodes the sheets as an XLSX workbook.
func Write(w io.Writer, sheets []Sheet) error {
	if len(sheets) == 0 {
		sheets = []Sheet{{Name: "Sheet1"}}
	}
	names := make([]string, len(sheets))
	for i, sh := range sheets {
		names[i] = uniqueSheetName(sh.Name, names[:i])
	}
	zw := zip.NewWriter(w)
	add := func(name, body string) error {
		f, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
		if err != nil {
			return err
		}
		if _, err := io.WriteString(f, body); err != nil {
			return err
		}
		return nil
	}
	parts := []struct {
		name string
		body string
	}{
		{"[Content_Types].xml", contentTypes(len(sheets))},
		{"_rels/.rels", rootRels()},
		{"xl/workbook.xml", workbookXML(names)},
		{"xl/_rels/workbook.xml.rels", workbookRels(len(sheets))},
		{"xl/styles.xml", stylesXML},
	}
	for i, sh := range sheets {
		parts = append(parts, struct {
			name string
			body string
		}{fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), sheetXML(sh)})
	}
	for _, p := range parts {
		if err := add(p.name, p.body); err != nil {
			return err
		}
	}
	return zw.Close()
}

// sheetXML renders one worksheet part.
func sheetXML(sh Sheet) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	b.WriteString(`<sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>`)
	b.WriteString(columnsXML(sh.Rows))
	b.WriteString(`<sheetData>`)
	for ri, row := range sh.Rows {
		b.WriteString(fmt.Sprintf(`<row r="%d">`, ri+1))
		for ci, raw := range row {
			cell := asCell(raw)
			style := cellStyle(cell, ri == 0)
			value := renderValue(cell.Value)
			if value == "" && style == styleNormal {
				continue // keep the XML small; empty cells need no node
			}
			b.WriteString(fmt.Sprintf(`<c r="%s%d" s="%d"`, colName(ci+1), ri+1, style))
			if isNumeric(cell.Value) {
				b.WriteString(`><v>` + value + `</v></c>`)
			} else {
				b.WriteString(` t="inlineStr"><is><t xml:space="preserve">` + escXML(value) + `</t></is></c>`)
			}
		}
		b.WriteString(`</row>`)
	}
	b.WriteString(`</sheetData></worksheet>`)
	return b.String()
}

// columnsXML estimates readable column widths (CJK characters count double),
// mirroring the old writer: at least 6, at most 42, +2 padding.
func columnsXML(rows [][]any) string {
	width := map[int]int{}
	maxCol := 0
	for _, row := range rows {
		for ci, raw := range row {
			if ci > maxCol {
				maxCol = ci
			}
			cell := asCell(raw)
			s := renderValue(cell.Value)
			n := 0
			for _, r := range s {
				if r > 0x2E80 {
					n += 2
				} else {
					n++
				}
			}
			if n > width[ci] {
				width[ci] = n
			}
		}
	}
	if maxCol == 0 && len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<cols>`)
	for ci := 0; ci <= maxCol; ci++ {
		w := width[ci] + 2
		if w < 6 {
			w = 6
		}
		if w > 42 {
			w = 42
		}
		b.WriteString(fmt.Sprintf(`<col min="%d" max="%d" width="%d" customWidth="1"/>`, ci+1, ci+1, w))
	}
	b.WriteString(`</cols>`)
	return b.String()
}

// cellStyle picks the display style for a cell. The first row of a sheet is
// always treated as a header row.
func cellStyle(c Cell, header bool) int {
	num := isNumeric(c.Value)
	switch {
	case header:
		return styleHeader
	case c.Bold && num:
		return styleNumBold
	case c.Bold:
		return styleBold
	case num:
		return styleNumber
	default:
		return styleNormal
	}
}

// asCell normalises a row value into a Cell.
func asCell(v any) Cell {
	if c, ok := v.(Cell); ok {
		return c
	}
	return Cell{Value: v}
}

// isNumeric reports whether v should be written as a numeric cell.
func isNumeric(v any) bool {
	switch v.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	}
	return false
}

// renderValue formats a value for XML output.
func renderValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case int:
		return strconv.Itoa(x)
	case int8:
		return strconv.FormatInt(int64(x), 10)
	case int16:
		return strconv.FormatInt(int64(x), 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint8:
		return strconv.FormatUint(uint64(x), 10)
	case uint16:
		return strconv.FormatUint(uint64(x), 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		return formatFloat(float64(x))
	case float64:
		return formatFloat(x)
	case jsonRaw:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

// jsonRaw lets callers pre-encode a cell body (rarely needed).
type jsonRaw string

// formatFloat avoids scientific notation and trailing zeros for integers.
func formatFloat(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return ""
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// colName converts a 1-based column number into its A1 letters.
func colName(n int) string {
	if n <= 0 {
		return "A"
	}
	var b []byte
	for n > 0 {
		n--
		b = append([]byte{byte('A' + n%26)}, b...)
		n /= 26
	}
	return string(b)
}

// escXML escapes text for XML and strips control characters that XML 1.0
// forbids (the same filter the old writer applied).
func escXML(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			if r == utf8.RuneError {
				continue
			}
			if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// uniqueSheetName sanitises and de-duplicates a worksheet name.
func uniqueSheetName(name string, used []string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Sheet"
	}
	replacer := strings.NewReplacer(":", " ", "\\", " ", "/", " ", "?", " ", "*", " ", "[", " ", "]", " ")
	name = replacer.Replace(name)
	if utf8.RuneCountInString(name) > 31 {
		name = string([]rune(name)[:31])
	}
	base := name
	for i := 2; i < 1000; i++ {
		if !contains(used, name) {
			return name
		}
		suffix := "_" + strconv.Itoa(i)
		if utf8.RuneCountInString(base)+len(suffix) > 31 {
			name = string([]rune(base)[:31-len(suffix)]) + suffix
		} else {
			name = base + suffix
		}
	}
	return name
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func contentTypes(n int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`)
	b.WriteString(`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`)
	b.WriteString(`<Default Extension="xml" ContentType="application/xml"/>`)
	b.WriteString(`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>`)
	b.WriteString(`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`)
	for i := 1; i <= n; i++ {
		b.WriteString(fmt.Sprintf(`<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, i))
	}
	b.WriteString(`</Types>`)
	return b.String()
}

func rootRels() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
		`</Relationships>`
}

func workbookXML(names []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>`)
	for i, name := range names {
		b.WriteString(fmt.Sprintf(`<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, escXML(name), i+1, i+1))
	}
	b.WriteString(`</sheets></workbook>`)
	return b.String()
}

func workbookRels(n int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i := 1; i <= n; i++ {
		b.WriteString(fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i, i))
	}
	b.WriteString(fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, n+1))
	b.WriteString(`</Relationships>`)
	return b.String()
}

// stylesXML defines the shared style table: normal, bold, thousands, header
// (bold + light fill) and bold thousands.
const stylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
	`<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
	`<fonts count="2"><font><sz val="11"/><name val="Calibri"/></font><font><b/><sz val="11"/><name val="Calibri"/></font></fonts>` +
	`<fills count="3"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill><fill><patternFill patternType="solid"><fgColor rgb="FFEDF2EF"/><bgColor indexed="64"/></patternFill></fill></fills>` +
	`<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders>` +
	`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
	`<cellXfs count="5">` +
	`<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` +
	`<xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/>` +
	`<xf numFmtId="3" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/>` +
	`<xf numFmtId="0" fontId="1" fillId="2" borderId="0" xfId="0" applyFont="1" applyFill="1"/>` +
	`<xf numFmtId="3" fontId="1" fillId="0" borderId="0" xfId="0" applyNumberFormat="1" applyFont="1"/>` +
	`</cellXfs>` +
	`<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles>` +
	`</styleSheet>`
