package xlsx

import (
	"archive/zip"
	"bytes"
	"io"
	"strings"
	"testing"
)

func readPart(t *testing.T, zr *zip.Reader, name string) string {
	t.Helper()
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer rc.Close()
		body, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(body)
	}
	t.Fatalf("zip entry %s not found", name)
	return ""
}

func TestWriteWorkbookParts(t *testing.T) {
	var buf bytes.Buffer
	err := Write(&buf, []Sheet{
		{Name: "汇总", Rows: [][]any{
			{"指标", "数值"},
			{"请求数", int64(12)},
			{"成本", 3.5},
			{"合计", Cell{Value: "总计", Bold: true}},
		}},
		{Name: "每日/用量", Rows: [][]any{{"日期", "请求"}, {"2026-10-01", 1}}},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip reader: %v", err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "xl/styles.xml", "xl/worksheets/sheet1.xml", "xl/worksheets/sheet2.xml"} {
		if !names[want] {
			t.Fatalf("missing zip part %q (have %v)", want, names)
		}
	}
	workbook := readPart(t, zr, "xl/workbook.xml")
	if !strings.Contains(workbook, `name="汇总"`) || !strings.Contains(workbook, `name="每日 用量"`) {
		t.Fatalf("workbook sheet names = %s", workbook)
	}
	sheet1 := readPart(t, zr, "xl/worksheets/sheet1.xml")
	if !strings.Contains(sheet1, `xml:space="preserve">指标`) {
		t.Fatalf("sheet1 missing inline string header: %s", sheet1)
	}
	if !strings.Contains(sheet1, "<v>12</v>") || !strings.Contains(sheet1, "<v>3.5</v>") {
		t.Fatalf("sheet1 missing numeric cells: %s", sheet1)
	}
	if !strings.Contains(sheet1, `r="A1" s="3" t="inlineStr"`) {
		t.Fatalf("header row is not styled: %s", sheet1)
	}
	if !strings.Contains(sheet1, `<pane ySplit="1"`) {
		t.Fatalf("sheet1 missing frozen header pane: %s", sheet1)
	}
	if !strings.Contains(sheet1, `s="1"`) {
		t.Fatalf("bold cell style missing: %s", sheet1)
	}
	styles := readPart(t, zr, "xl/styles.xml")
	if !strings.Contains(styles, "numFmtId=\"3\"") {
		t.Fatalf("styles missing thousands number format: %s", styles)
	}
}

func TestWriteDefaultsAndEscaping(t *testing.T) {
	var buf bytes.Buffer
	// No sheets => a single default sheet. Text must be XML-escaped.
	if err := Write(&buf, []Sheet{}); err != nil {
		t.Fatalf("Write empty: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip reader: %v", err)
	}
	if !strings.Contains(readPart(t, zr, "xl/workbook.xml"), `name="Sheet1"`) {
		t.Fatal("default sheet name missing")
	}

	buf.Reset()
	if err := Write(&buf, []Sheet{{Name: "x", Rows: [][]any{{`<a&b>"'`}}}}); err != nil {
		t.Fatalf("Write escape: %v", err)
	}
	zr, err = zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip reader: %v", err)
	}
	sheet := readPart(t, zr, "xl/worksheets/sheet1.xml")
	if !strings.Contains(sheet, "&lt;a&amp;b&gt;&quot;&apos;") {
		t.Fatalf("xml escaping missing: %s", sheet)
	}
	if strings.Contains(sheet, "<a&b>") {
		t.Fatalf("raw markup leaked into sheet: %s", sheet)
	}
}
