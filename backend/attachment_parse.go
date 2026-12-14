package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

type fileSegment struct {
	Text, Section string
	Page          *int
}
type parseResult struct {
	Status   string
	Warnings []string
	Coverage map[string]int
	Segments []fileSegment
}

func (r *parseResult) warn(message string) {
	for _, w := range r.Warnings {
		if w == message {
			return
		}
	}
	r.Warnings = append(r.Warnings, message)
}

const textLimit = 5000000

func (r *parseResult) add(text, section string, page *int) bool {
	for len(text) > 0 {
		if len(r.Segments) >= 4096 {
			r.warn("片段数量达到上限")
			return false
		}
		limit := min(16384, textLimit-r.Coverage["characters"])
		n, pos := 0, 0
		for pos < len(text) && n < limit {
			_, size := utf8.DecodeRuneInString(text[pos:])
			pos += size
			n++
		}
		r.Segments = append(r.Segments, fileSegment{text[:pos], section, page})
		text = text[pos:]
		r.Coverage["characters"] += n
		if r.Coverage["characters"] >= textLimit {
			r.warn("提取字符数达到上限")
			return false
		}
	}
	return true
}

func emitDocument(f *os.File, ext string, w io.Writer) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	result := parseDocument(f, info.Size(), ext)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(result)
}

func parseDocument(src io.ReaderAt, size int64, ext string) parseResult {
	r := parseResult{Warnings: []string{}, Coverage: map[string]int{"characters": 0}}
	input := bufio.NewReader(io.NewSectionReader(src, 0, size))
	sig, _ := input.Peek(8)
	var err error
	switch {
	case ext == ".txt" || ext == ".md":
		for _, magic := range []string{"%PDF-", "PK\x03\x04", "\x7fELF", "\xd0\xcf\x11\xe0"} {
			if bytes.HasPrefix(sig, []byte(magic)) {
				return parseFailure("文件内容与文本格式不符")
			}
		}
		if bytes.HasPrefix(sig, []byte("\xef\xbb\xbf")) {
			_, _ = input.Discard(3)
		}
		err = r.readText(input)
	case ext == ".pdf" && bytes.HasPrefix(sig, []byte("%PDF-")):
		err = r.readPDF(src, size)
	case ext == ".docx" && bytes.HasPrefix(sig, []byte("PK\x03\x04")):
		err = r.readWord(src, size)
	default:
		return parseFailure("文件内容与支持的格式不符")
	}
	if err != nil {
		return parseFailure("文件结构或编码无效，无法解析")
	}
	if r.Status == "needs_ocr" {
		return r
	}
	for _, p := range r.Segments {
		if strings.TrimSpace(p.Text) != "" {
			r.Status = "ready"
			if len(r.Warnings) > 0 {
				r.Status = "partial"
			}
			return r
		}
	}
	return parseFailure("未提取到可用文字")
}

func parseFailure(reason string) parseResult {
	return parseResult{Status: "failed", Warnings: []string{reason}, Coverage: map[string]int{}}
}

func (r *parseResult) readText(in *bufio.Reader) error {
	for {
		var b strings.Builder
		for range 16384 {
			c, n, err := in.ReadRune()
			if err == io.EOF {
				break
			}
			if err != nil || c == utf8.RuneError && n == 1 || c < 32 && !strings.ContainsRune("\t\r\n\f", c) {
				return errIntegrity
			}
			b.WriteRune(c)
		}
		if b.Len() == 0 || !r.add(b.String(), fmt.Sprintf("字符 %d 起", r.Coverage["characters"]+1), nil) {
			return nil
		}
	}
}

func (r *parseResult) readPDF(src io.ReaderAt, size int64) error {
	doc, err := pdf.NewReader(src, size)
	if err != nil || !doc.Trailer().Key("Encrypt").IsNull() {
		return errIntegrity
	}
	pages := doc.NumPage()
	r.Coverage["pages"] = pages
	if pages >= 500 {
		r.warn("PDF 页数达到上限")
	}
	blank := 0
	for i := 1; i <= min(pages, 500); i++ {
		p := doc.Page(i)
		r.Coverage["inspected_pages"]++
		label := fmt.Sprintf("第 %d 页", i)
		text, err := p.GetPlainText(nil)
		if err != nil {
			r.warn(label + "解析失败")
			continue
		}
		objects := p.Resources().Key("XObject")
		for _, key := range objects.Keys() {
			if objects.Key(key).Key("Subtype").Name() == "Image" {
				r.warn(label + "含图片，未识别图片内容")
				break
			}
		}
		if strings.TrimSpace(text) == "" {
			blank++
			r.warn(label + "未提取到文字，可能需要 OCR")
			continue
		}
		if !r.add(text, label, &i) {
			break
		}
	}
	if blank > 0 && blank == r.Coverage["inspected_pages"] {
		r.Status = "needs_ocr"
	}
	return nil
}

func (r *parseResult) readWord(src io.ReaderAt, size int64) error {
	z, err := zip.NewReader(src, size)
	if err != nil || len(z.File) > 10000 {
		return errIntegrity
	}
	names := map[string]bool{}
	var total uint64
	var doc *zip.File
	for _, f := range z.File {
		if names[f.Name] || f.UncompressedSize64 > 100<<20 {
			return errIntegrity
		}
		names[f.Name] = true
		total += f.UncompressedSize64
		if total > 200<<20 {
			return errIntegrity
		}
		if f.Name == "word/document.xml" {
			doc = f
		}
		for _, prefix := range []string{"word/header", "word/footer", "word/footnotes", "word/endnotes"} {
			if strings.HasPrefix(f.Name, prefix) {
				r.warn("页眉、页脚或注释正文未纳入提取")
			}
		}
	}
	if doc == nil || !names["[Content_Types].xml"] || !names["_rels/.rels"] {
		return errIntegrity
	}
	f, err := doc.Open()
	if err != nil {
		return err
	}
	defer f.Close()
	return r.readBody(xml.NewDecoder(f))
}

const wordNS = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"

func (r *parseResult) readBody(d *xml.Decoder) error {
	var b strings.Builder
	depth, block, row, cell := 0, 0, 0, 0
	var body, seen, table, paragraph, text bool
	for {
		tok, err := d.Token()
		if err == io.EOF && seen && depth == 0 {
			return nil
		}
		if err != nil {
			return errIntegrity
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > 256 || depth == 1 && (t.Name.Space != wordNS || t.Name.Local != "document") {
				return errIntegrity
			}
			if t.Name.Space != wordNS {
				if body {
					r.warn("存在未提取的文档结构或修订内容")
				}
				if err = d.Skip(); err != nil {
					return err
				}
				depth--
				continue
			}
			name := t.Name.Local
			if depth == 2 && name == "body" {
				if seen {
					return errIntegrity
				}
				seen = true
				body = true
				continue
			}
			if !body {
				continue
			}
			if depth == 3 && (name == "tbl" || name == "p") {
				block++
				row = 0
				b.Reset()
			}
			switch name {
			case "tbl":
				if depth > 3 {
					r.warn("嵌套表格未纳入提取")
					if err = d.Skip(); err != nil {
						return err
					}
					depth--
					continue
				}
				table = true
			case "tr":
				if table {
					row++
					cell = 0
					b.Reset()
				}
			case "tc":
				if table {
					if cell > 0 {
						b.WriteByte('\t')
					}
					cell++
					paragraph = false
				}
			case "p":
				if table && paragraph {
					b.WriteByte('\n')
				}
				paragraph = true
			case "t":
				text = true
			case "tab":
				if paragraph {
					b.WriteByte('\t')
				}
			case "br", "cr":
				if paragraph {
					b.WriteByte('\n')
				}
			case "drawing", "pict", "object", "txbxContent", "sdt", "ins", "del":
				r.warn("图片、嵌入对象或修订内容未纳入提取")
				if err = d.Skip(); err != nil {
					return err
				}
				depth--
				continue
			default:
				if depth == 3 && name != "sectPr" {
					r.warn("存在未提取的文档结构或修订内容")
				}
			}
		case xml.CharData:
			if body && text {
				b.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "body":
				body = false
			case "t":
				text = false
			case "tbl":
				table = false
			case "p":
				if body && depth == 3 && !r.add(b.String(), fmt.Sprintf("正文块 %d", block), nil) {
					return nil
				}
			case "tr":
				if body && table && !r.add(b.String(), fmt.Sprintf("正文块 %d 表格行 %d", block, row), nil) {
					return nil
				}
			}
			depth--
		}
	}
}
