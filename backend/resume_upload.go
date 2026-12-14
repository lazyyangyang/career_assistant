package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

const maxResumeBytes = 10 << 20

var invalidResume = errors.New("invalid resume")
var pdfSlots = make(chan struct{}, 2)

func resumeUpload(w http.ResponseWriter, r *http.Request) (resumeInput, bool) {
	var in resumeInput
	r.Body = http.MaxBytesReader(w, r.Body, maxResumeBytes+(1<<20))
	if err := r.ParseMultipartForm(maxResumeBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			failure(w, 413, "上传文件过大")
		} else {
			failure(w, 422, "请上传简历文件")
		}
		return in, false
	}
	defer r.MultipartForm.RemoveAll()
	f, h, err := r.FormFile("file")
	if err != nil {
		failure(w, 422, "请上传简历文件")
		return in, false
	}
	defer f.Close()
	if h.Size > maxResumeBytes {
		failure(w, 413, "上传文件过大")
		return in, false
	}
	raw, err := io.ReadAll(f)
	if err != nil || len(raw) == 0 {
		failure(w, 400, "上传文件为空")
		return in, false
	}
	switch strings.ToLower(filepath.Ext(h.Filename)) {
	case ".txt":
		in.Content = strings.ToValidUTF8(string(raw), "")
	case ".docx":
		in.Content, err = docxText(raw)
	case ".pdf":
		select {
		case pdfSlots <- struct{}{}:
			in.Content, err = pdfText(r.Context(), raw)
			<-pdfSlots
		default:
			failure(w, 503, "简历服务忙，请稍后重试")
			return in, false
		}
	default:
		failure(w, 400, "仅支持 PDF / TXT / DOCX 文件")
		return in, false
	}
	in.Content = strings.TrimSpace(in.Content)
	if err != nil || in.Content == "" || !utf8.ValidString(in.Content) || len(in.Content) > maxResumeBytes {
		failure(w, 400, "未解析到可用文本内容")
		return in, false
	}
	title := r.PostFormValue("title")
	if title == "" {
		title = h.Filename
	}
	if utf8.RuneCountInString(title) > 128 {
		title = string([]rune(title)[:128])
	}
	in.Title = &title
	return in, true
}

// Only extract top-level body paragraphs, matching python-docx Document.paragraphs.
func docxText(raw []byte) (string, error) {
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", err
	}
	for _, file := range z.File {
		if file.Name != "word/document.xml" {
			continue
		}
		if file.UncompressedSize64 > 20<<20 {
			return "", invalidResume
		}
		f, err := file.Open()
		if err != nil {
			return "", err
		}
		defer f.Close()
		d := xml.NewDecoder(io.LimitReader(f, (20<<20)+1))
		var out strings.Builder
		var depth, body, para, text int
		for {
			tok, err := d.Token()
			if err == io.EOF {
				return out.String(), nil
			}
			if err != nil {
				return "", err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				depth++
				if depth > 128 {
					return "", invalidResume
				}
				switch t.Name.Local {
				case "body":
					body = depth
				case "p":
					if body != 0 && depth == body+1 {
						para = depth
					}
				case "t":
					if para != 0 {
						text = depth
					}
				case "tab":
					if para != 0 {
						out.WriteByte('\t')
					}
				case "br", "cr":
					if para != 0 {
						out.WriteByte('\n')
					}
				}
			case xml.CharData:
				if text != 0 {
					out.Write(t)
				}
			case xml.EndElement:
				if depth == text {
					text = 0
				}
				if depth == para {
					out.WriteByte('\n')
					para = 0
				}
				if depth == body {
					body = 0
				}
				depth--
			}
			if out.Len() > maxResumeBytes {
				return "", invalidResume
			}
		}
	}
	return "", invalidResume
}

// Isolate parser failures from HTTP requests. Never pass database or signing secrets.
func pdfText(parent context.Context, raw []byte) (string, error) {
	if !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return "", invalidResume
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--resume-pdf")
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(raw)
	out, err := cmd.Output()
	if err != nil || len(out) > maxResumeBytes {
		return "", invalidResume
	}
	return string(out), nil
}

func extractPDF() error {
	debug.SetMemoryLimit(192 << 20)
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxResumeBytes+1))
	if err != nil || len(raw) > maxResumeBytes {
		return invalidResume
	}
	r, err := pdf.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return err
	}
	if n := r.NumPage(); n < 1 || n > 100 {
		return invalidResume
	}
	text, err := r.GetPlainText()
	if err != nil {
		return err
	}
	_, err = io.Copy(os.Stdout, io.LimitReader(text, maxResumeBytes+1))
	return err
}
