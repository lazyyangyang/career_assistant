package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

type cleanupReport struct {
	Database string `json:"database"`
	Root     string `json:"root"`
	Execute  bool   `json:"execute"`
	Expired  int    `json:"expired"`
	Released int64  `json:"reserved_bytes_released"`
	Repairs  int    `json:"quota_repairs"`
	Files    int    `json:"files"`
	Bytes    int64  `json:"bytes"`
	Missing  int    `json:"missing_originals"`
}

func maintenanceCommand(db *sql.DB, target string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("maintain-attachments", flag.ContinueOnError)
	execute := fs.Bool("execute", false, "apply changes")
	database := fs.String("confirm-database", "", "target address/database from preview")
	root := fs.String("confirm-root", "", "absolute directory from preview")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path, err := filepath.Abs(storagePath())
	if err != nil {
		return err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if fs.NArg() != 0 || *execute && (*database != target || *root != path) {
		return errors.New("confirm the exact database and root shown in preview")
	}
	limits, err := fileLimits()
	if err != nil {
		return err
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	report := cleanupReport{Database: target, Root: path, Execute: *execute}
	if err = report.sweep(context.Background(), db, dir, limits); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

var stagedName = regexp.MustCompile("^[0-9a-f]{32}[.]staging$")
var chunkName = regexp.MustCompile("^chunk-[0-9]+$")

func (c *cleanupReport) remove(root *os.Root, path string, cutoff int64) error {
	st, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || cutoff != 0 && st.ModTime().Unix() >= cutoff {
		return nil
	}
	c.Files++
	c.Bytes += st.Size()
	if c.Execute {
		if err = root.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (c *cleanupReport) sweep(ctx context.Context, db *sql.DB, root *os.Root, l attachmentLimits) error {
	var now int64
	var active bool
	err := db.QueryRowContext(ctx, `SELECT UNIX_TIMESTAMP(),EXISTS(SELECT 1 FROM attachment_uploads WHERE state='uploading' AND expires_at>UNIX_TIMESTAMP())`).Scan(&now, &active)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM attachments")
	if err != nil {
		return err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		ids[id] = true
	}
	if err = rows.Err(); err != nil {
		return err
	}
	entries, err := readDirectory(root, ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() && validID.MatchString(e.Name()) {
			ids[e.Name()] = true
		}
		if !active && stagedName.MatchString(e.Name()) {
			if err = c.remove(root, e.Name(), now-max(l.Lifetime, 300)); err != nil {
				return err
			}
		}
	}
	for id := range ids {
		if !validID.MatchString(id) {
			continue
		}
		if err = c.cleanOne(ctx, db, root, id, now, l); err != nil {
			return err
		}
	}
	return nil
}

func readDirectory(root *os.Root, path string) ([]os.DirEntry, error) {
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func (c *cleanupReport) cleanOne(parent context.Context, db *sql.DB, root *os.Root, id string, now int64, l attachmentLimits) error {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !c.Execute, Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := `SELECT a.size_bytes,a.storage_key IS NOT NULL,UNIX_TIMESTAMP(a.updated_at)<=?,
 u.id,u.state,u.expires_at,u.reserved_bytes FROM attachments a LEFT JOIN attachment_uploads u ON u.attachment_id=a.id WHERE a.id=?`
	if c.Execute {
		q += " FOR UPDATE"
	}
	var size, expires, reserved int64
	var original, old bool
	var upload, state string
	err = tx.QueryRowContext(ctx, q, now-l.Retention, id).Scan(&size, &original, &old, &upload, &state, &expires, &reserved)
	orphan := errors.Is(err, sql.ErrNoRows)
	if err != nil && !orphan {
		return err
	}
	dir, err := root.Lstat(id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if dir != nil && !dir.IsDir() {
		return nil
	}
	cutoff := now - l.Lifetime
	retired := false
	if orphan {
		if dir == nil || dir.ModTime().Unix() >= cutoff {
			return nil
		}
	} else {
		if original {
			f, e := root.Lstat(id + "/original")
			if e != nil || !f.Mode().IsRegular() {
				c.Missing++
			}
		}
		var protected bool
		if err = tx.QueryRowContext(ctx, "SELECT "+fileProtected+" FROM attachments a WHERE a.id=?", id).Scan(&protected); err != nil {
			return err
		}
		if protected {
			return nil
		}
		expired := state == "uploading" && expires <= now || (state == "uploaded" || state == "failed") && old
		retired = expired || state == "expired" || state == "canceled"
		expected := int64(0)
		if state == "uploading" || state == "verifying" {
			expected = size
		}
		if retired {
			if expired {
				c.Expired++
			}
			c.Released += reserved
			if c.Execute {
				if err = retireFile(ctx, tx, id); err != nil {
					return err
				}
			}
		} else if expected != reserved {
			c.Repairs++
			if c.Execute {
				if _, err = tx.ExecContext(ctx, "UPDATE attachment_uploads SET reserved_bytes=? WHERE id=?", expected, upload); err != nil {
					return err
				}
			}
		}
	}
	// Commit tombstones before touching originals. Keep active uploads locked
	// while checking for uncommitted chunks left by interrupted publications.
	if retired || orphan {
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	if dir == nil {
		if !retired && !orphan {
			return tx.Commit()
		}
		return nil
	}
	entries, err := readDirectory(root, id)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		path := id + "/" + name
		chunk := chunkName.MatchString(name)
		stage := stagedName.MatchString(name)
		if !chunk && !stage && name != "original" {
			continue
		}
		age := int64(0)
		switch {
		case retired:
		case orphan || stage:
			age = cutoff
		case chunk && state == "uploaded":
		case chunk && state == "uploading":
			var found bool
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM attachment_chunks WHERE upload_id=? AND storage_key=?)", upload, path).Scan(&found); err != nil {
				return err
			}
			if found {
				continue
			}
		default:
			continue
		}
		if err = c.remove(root, path, age); err != nil {
			return err
		}
	}
	if !retired && !orphan {
		return tx.Commit()
	}
	if c.Execute {
		remaining, err := readDirectory(root, id)
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			return root.Remove(id)
		}
	}
	return nil
}
