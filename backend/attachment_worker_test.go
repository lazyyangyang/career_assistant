package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestAttachmentDocuments(t *testing.T) {
	for _, tc := range []struct{ ext, input, want string }{
		{".txt", "\ufeff中文\r\nhello", "ready"}, {".md", "# 简历", "ready"},
		{".txt", "\x00", "failed"}, {".md", "\xff", "failed"}, {".txt", "%PDF-1.4", "failed"},
		{".docx", "PK\x03\x04bad", "failed"}, {".pdf", "not PDF", "failed"}, {".txt", "   ", "failed"},
	} {
		r := parseDocument(strings.NewReader(tc.input), int64(len(tc.input)), tc.ext)
		if r.Status != tc.want {
			t.Fatal(tc.ext, r)
		}
	}
	text := strings.Repeat("字", 16385)
	r := parseDocument(strings.NewReader(text), int64(len(text)), ".txt")
	if len(r.Segments) != 2 || r.Segments[1].Section != "字符 16385 起" || r.Coverage["characters"] != 16385 {
		t.Fatal("unicode offsets")
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, xml := range map[string]string{
		"[Content_Types].xml": "", "_rels/.rels": "", "word/header1.xml": "",
		"word/document.xml": `<w:document xmlns:w="` + wordNS + `"><w:body>
 <w:p><w:r><w:t>正文</w:t></w:r></w:p>
 <w:tbl><w:tr><w:tc><w:p><w:r><w:t>A</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>B</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
 </w:body></w:document>`,
	} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(xml)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	r = parseDocument(bytes.NewReader(buf.Bytes()), int64(buf.Len()), ".docx")
	if r.Status != "partial" || len(r.Segments) != 2 || r.Segments[1].Text != "A\tB" || r.Segments[1].Section != "正文块 2 表格行 1" {
		t.Fatal(r)
	}
}

func TestAttachmentMerge(t *testing.T) {
	s := testStore(t)
	j := fileJob{Attachment: newID(), Token: newID(), Size: 6, Chunk: 4, Count: 2, Digest: testDigest("abcdef")}
	for i, str := range []string{"abcd", "ef"} {
		if _, err := s.write(j.Attachment, &i, strings.NewReader(str), int64(len(str)), testDigest(str)); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	bad := j
	bad.Digest = testDigest("xxxxxx")
	if err := bad.merge(ctx, s); !errors.Is(err, errIntegrity) {
		t.Fatal(err)
	}
	if _, err := s.root.Stat(j.Attachment + "/original"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published invalid original")
	}
	j.Token = newID()
	if err := j.merge(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := s.root.Link(j.tempKey(), j.Attachment+"/original"); err != nil {
		t.Fatal(err)
	}
	j.Token = newID()
	if err := j.merge(ctx, s); err != nil || !j.existing {
		t.Fatal("interrupted publication", err)
	}
}

func checkFileLeases(t *testing.T, db *sql.DB, s *attachments, uid string) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	create := func() *fileJob {
		v, err := s.reserve(ctx, db, uid, uploadInit{newID(), "a.txt", 3, testDigest("abc"), "text/plain"})
		must(err)
		path := newID() + ".staging"
		must(s.store.root.WriteFile(path, []byte("abc"), 0600))
		_, err = s.transfer(ctx, db, uid, v.ID, "PUT", &stagedChunk{path, testDigest("abc"), 0, 3})
		must(err)
		_, err = s.transfer(ctx, db, uid, v.ID, "POST", nil)
		must(err)
		j, err := claimFileJob(ctx, db, "owner")
		must(err)
		if j == nil || j.Attachment != v.Attachment {
			t.Fatal("missing claim")
		}
		return j
	}
	j := create()
	if next, err := claimFileJob(ctx, db, "other"); err != nil || next != nil {
		t.Fatal("duplicate claim", err)
	}
	_, err := db.Exec("UPDATE attachment_jobs SET lease_until=0 WHERE id=?", j.ID)
	must(err)
	next, err := claimFileJob(ctx, db, "other")
	must(err)
	if next == nil || next.Attempt != 2 || j.heartbeat(ctx, db) {
		t.Fatal("lease takeover")
	}
	if err = j.finish(ctx, db, s.store, nil, "INVALID_FILE"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("stale commit", err)
	}
	must(next.execute(ctx, db, s))
	parse, err := claimFileJob(ctx, db, "parser")
	must(err)
	if parse == nil || parse.Kind != "parse" {
		t.Fatal("no parse job")
	}
	result := parseDocument(strings.NewReader("abc"), 3, ".txt")
	must(parse.finish(ctx, db, s.store, &result, ""))
	var text string
	must(db.QueryRow("SELECT text FROM attachment_segments WHERE attachment_id=? AND result_version=1", j.Attachment).Scan(&text))
	if text != "abc" {
		t.Fatal(text)
	}
	j = create()
	var upload string
	must(db.QueryRow("SELECT id FROM attachment_uploads WHERE attachment_id=?", j.Attachment).Scan(&upload))
	must(j.merge(ctx, s.store))
	_, err = s.transfer(ctx, db, uid, upload, "DELETE", nil)
	must(err)
	if err = j.finish(ctx, db, s.store, nil, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("canceled commit", err)
	}
	if _, err = s.store.root.Stat(j.Attachment + "/original"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published after cancel")
	}
	j = create()
	_, err = db.Exec("UPDATE attachment_jobs SET attempt=4,lease_until=0 WHERE id=?", j.ID)
	must(err)
	last, err := claimFileJob(ctx, db, "other")
	must(err)
	if last != nil {
		t.Fatal("attempt limit")
	}
	must(db.QueryRow("SELECT error FROM attachment_jobs WHERE id=?", j.ID).Scan(&text))
	if text != "LEASE_RETRIES_EXHAUSTED" {
		t.Fatal(text)
	}
}
