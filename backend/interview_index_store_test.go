package main

import (
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestIndexVector(t *testing.T) {
	for _, v := range [][]float64{{0, 0}, {1}, {1, math.NaN()}, {math.Inf(1), 1}} {
		if _, err := encodeIndexVector(v, 2); !errors.Is(err, errIndexVector) {
			t.Fatal(v, err)
		}
	}
	if _, err := decodeIndexVector([]byte{1}, 1); err == nil {
		t.Fatal("truncated vector")
	}
	v := make([]float64, 4096)
	v[0], v[1], v[2] = math.SmallestNonzeroFloat64, math.MaxFloat64, math.Copysign(0, -1)
	data, err := encodeIndexVector(v, len(v))
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeIndexVector(data, len(v))
	if err != nil || !reflect.DeepEqual(got, v) || !math.Signbit(got[2]) {
		t.Fatal("binary64 round trip", err)
	}
}

func checkIndexStorage(t *testing.T, db *sql.DB, uid, other string) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	exec := func(q string, args ...any) { t.Helper(); _, err := db.Exec(q, args...); must(err) }
	migration, err := os.ReadFile("migrations/008_interview_indexes.sql")
	must(err)
	for _, q := range strings.Split(string(migration), ";") {
		if strings.TrimSpace(q) != "" {
			exec(q)
		}
	}
	client := testEmbeddingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"index":1,"embedding":[1,0,3.141592653589793]},{"index":0,"embedding":[0.125,-1,0]}]}`))
	})
	profile, err := currentIndexProfile()
	must(err)
	if profile.Characters != 128 || profile != client.profile {
		t.Fatal(profile)
	}
	aid := newID()
	k := indexKey{uid, aid, 1, profile}
	text := strings.Repeat("中", 128) + "😀"
	exec(`INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,upload_status,parse_status,result_version,warnings,coverage)
 VALUES(?,?,'项目.md',?,?, 'uploaded','ready',1,JSON_ARRAY(),JSON_OBJECT('characters',129))`, aid, uid, len(text), testDigest(text))
	exec(`INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,page,section,text,token_estimate,warnings)
 VALUES(?,?,1,0,4,'章节',?,129,JSON_ARRAY())`, newID(), aid, text)
	tx, err := db.Begin()
	must(err)
	defer tx.Rollback()
	id, err := k.insert(ctx, tx)
	must(err)
	coverage, err := k.checkFile(ctx, tx, false)
	must(err)
	chunks, sourceHash, err := k.source(ctx, tx, coverage)
	must(err)
	must(tx.Commit())
	if len(chunks) != 2 {
		t.Fatal(len(chunks))
	}
	denied := func(key indexKey, want error) {
		t.Helper()
		got, rows, err := key.readReady(ctx, db)
		if !errors.Is(err, want) || got != "" || rows != nil {
			t.Fatal("unexpected read", err, got, len(rows))
		}
	}
	denied(k, errIndexNotReady)
	claim := indexClaim{k, id, newID(), 1}
	exec("UPDATE interview_indexes SET status='building',lease_token=?,generation=1,lease_until=UNIX_TIMESTAMP()+120 WHERE id=?", claim.Token, id)
	var batch []indexedChunk
	must(client.embedChunks(ctx, profile, chunks, func() error { return nil }, func(rows []indexedChunk) error {
		batch = append(batch, rows...)
		return nil
	}))
	if len(batch) != 2 || batch[0].Vector[0] != 0.125 || batch[1].Vector[2] != math.Pi {
		t.Fatal("embedding alignment")
	}
	digest, err := indexManifest(batch)
	must(err)
	stale := claim
	stale.Generation++
	if !errors.Is(stale.stage(ctx, db, batch), errIndexNotReady) {
		t.Fatal("stale claim")
	}
	invalid := []indexedChunk{batch[0], {chunks[1], []float64{0, 0, 0}}}
	if !errors.Is(claim.stage(ctx, db, invalid), errIndexVector) {
		t.Fatal("invalid batch accepted")
	}
	must(claim.stage(ctx, db, batch[:1]))
	denied(k, errIndexNotReady)
	if !errors.Is(claim.publish(ctx, db, sourceHash, digest), errIndexIntegrity) {
		t.Fatal("incomplete publication")
	}
	must(claim.stage(ctx, db, batch[1:]))
	exec("UPDATE interview_indexes SET lease_until=UNIX_TIMESTAMP()-1 WHERE id=?", id)
	if !errors.Is(claim.publish(ctx, db, sourceHash, digest), errIndexNotReady) {
		t.Fatal("expired lease")
	}
	exec("UPDATE interview_indexes SET lease_until=UNIX_TIMESTAMP()+120 WHERE id=?", id)
	exec("UPDATE attachment_segments SET page=5 WHERE attachment_id=?", aid)
	if !errors.Is(claim.publish(ctx, db, sourceHash, digest), errIndexIntegrity) {
		t.Fatal("source drift")
	}
	exec("UPDATE attachment_segments SET page=4 WHERE attachment_id=?", aid)
	denied(k, errIndexNotReady)
	must(claim.publish(ctx, db, sourceHash, digest))
	got, rows, err := k.readReady(ctx, db)
	must(err)
	if got != id || !reflect.DeepEqual(rows, batch) {
		t.Fatal("manifest mismatch")
	}
	wrong := k
	wrong.Owner = other
	denied(wrong, errIndexNotReady)
	wrong = k
	wrong.Profile.Endpoint = "https://other.example.org"
	denied(wrong, errIndexNotReady)
	exec("UPDATE attachments SET result_version=2 WHERE id=?", aid)
	denied(k, errIndexNotReady)
	exec("UPDATE attachments SET result_version=1 WHERE id=?", aid)
	exec("UPDATE interview_index_chunks SET vector_data=? WHERE index_id=? AND ordinal=0", mustVector(t, []float64{1, 2, 3}), id)
	denied(k, errIndexIntegrity)
	exec("DELETE FROM interview_index_chunks WHERE index_id=? AND ordinal=0", id)
	denied(k, errIndexIntegrity)
	cleanup, err := db.Begin()
	must(err)
	defer cleanup.Rollback()
	must(retireFile(ctx, cleanup, aid))
	must(cleanup.Commit())
	var remaining int
	must(db.QueryRow("SELECT (SELECT COUNT(*) FROM interview_indexes WHERE id=?)+(SELECT COUNT(*) FROM interview_index_chunks WHERE index_id=?)", id, id).Scan(&remaining))
	if remaining != 0 {
		t.Fatal("retired file retained index data")
	}
}

func mustVector(t *testing.T, v []float64) []byte {
	t.Helper()
	data, err := encodeIndexVector(v, len(v))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
