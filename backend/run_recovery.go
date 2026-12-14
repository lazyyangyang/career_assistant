package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Retry only rolled-back database writes, never the executor call.
func retryWrite(ctx context.Context, write func() error) error {
	for i := 0; ; i++ {
		err := write()
		var e *mysql.MySQLError
		if i >= 2 || !errors.As(err, &e) || (e.Number != 1205 && e.Number != 1213) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(i+1) * 100 * time.Millisecond):
		}
	}
}

func notifyTerminal(ctx context.Context, e *runEvents, v runView) {
	if e != nil {
		_ = e.publish(ctx, v, terminalName(v.Status), v)
	}
}

// All transitions that touch messages lock the session before the run.
// A candidate selected by the sweeper may have renewed or finished meanwhile.
func stopRun(ctx context.Context, db *sql.DB, c runConfig, uid, id string, requested bool) (runView, error) {
	var v runView
	changed := false
	err := retryWrite(ctx, func() error {
		changed = false
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var sid string
		if err = tx.QueryRowContext(ctx, "SELECT session_id FROM chat_runs WHERE id=? AND user_id=?", id, uid).Scan(&sid); err != nil {
			return err
		}
		if _, err = lockChat(ctx, tx, uid, sid); err != nil {
			return err
		}
		v, err = readRun(ctx, tx, uid, "id=? FOR UPDATE", id)
		if err != nil {
			return err
		}
		if v.Status != "running" && v.Status != "queued" {
			return nil
		}
		var expired bool
		if err = tx.QueryRowContext(ctx, `SELECT IF(status='queued',created_at<=NOW(6)-INTERVAL ? SECOND,lease_until<=UNIX_TIMESTAMP())
 FROM chat_runs WHERE id=?`, c.queueTimeout, id).Scan(&expired); err != nil {
			return err
		}
		if !requested && !expired {
			return nil
		}
		if requested {
			v.Cancel = true
			if v.Status == "running" && !expired {
				if _, err = tx.ExecContext(ctx, "UPDATE chat_runs SET cancel_requested=1 WHERE id=?", id); err != nil {
					return err
				}
				return tx.Commit()
			}
		}
		switch {
		case v.Cancel:
			v.Status = "cancelled"
		case v.Status == "queued":
			v.Status = "failed"
			code := "queue_timeout"
			v.Error = &code
		default:
			v.Status = "interrupted"
			code := "worker_lost"
			v.Error = &code
		}
		if err = finishChatTurn(ctx, tx, uid, sid, v.Assistant, v.Result); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE chat_runs SET status=?,error_code=?,cancel_requested=?,lease_until=NULL WHERE id=?", v.Status, v.Error, v.Cancel, id); err != nil {
			return err
		}
		changed = true
		return tx.Commit()
	})
	if err == nil && changed {
		notifyTerminal(ctx, c.events, v)
	}
	return v, err
}

func reconcileRuns(ctx context.Context, db *sql.DB, c runConfig) error {
	rows, err := db.QueryContext(ctx, `SELECT user_id,id FROM chat_runs WHERE
 (status='queued' AND created_at<=NOW(6)-INTERVAL ? SECOND)
 OR (status='running' AND lease_until<=UNIX_TIMESTAMP())
 ORDER BY created_at,id LIMIT 50`, c.queueTimeout)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending [][2]string
	for rows.Next() {
		var pair [2]string
		if err = rows.Scan(&pair[0], &pair[1]); err != nil {
			return err
		}
		pending = append(pending, pair)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// Release the scan connection before opening a write transaction.
	rows.Close()
	var first error
	for _, pair := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err = stopRun(ctx, db, c, pair[0], pair[1], false)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && first == nil {
			first = err
		}
	}
	return first
}

func watchRuns(ctx context.Context, db *sql.DB, c runConfig) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		cycle, stop := context.WithTimeout(ctx, 5*time.Second)
		err := reconcileRuns(cycle, db, c)
		stop()
		if err != nil && ctx.Err() == nil {
			log.Print("run reconciliation deferred")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func checkpoint(ctx context.Context, db *sql.DB, j claimedRun, lease int, text string) (bool, error) {
	var cancelled bool
	err := retryWrite(ctx, func() error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		s, err := lockChat(ctx, tx, j.uid, j.sid)
		if err != nil {
			return err
		}
		if s.pending.String != j.reply {
			return lostRun
		}
		var previous string
		err = tx.QueryRowContext(ctx, "SELECT cancel_requested,result_text FROM chat_runs"+ownsRun+" FOR UPDATE", j.id, j.worker, j.attempt).Scan(&cancelled, &previous)
		if errors.Is(err, sql.ErrNoRows) {
			return lostRun
		}
		if err != nil || cancelled {
			return err
		}
		if text != previous {
			_, err = tx.ExecContext(ctx, "UPDATE chat_messages SET content=? WHERE session_id=? AND id=?", text, j.sid, j.reply)
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE chat_runs SET result_text=?,lease_until=UNIX_TIMESTAMP()+? WHERE id=?", text, lease, j.id)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	return cancelled, err
}
