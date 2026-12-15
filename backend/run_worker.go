package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type runConfig struct {
	providers                                      chatProviders
	queueTimeout                                   int
	events                                         *runEvents
	eventLimit, eventTTL                           int
	enabled                                        bool
	perUser, capacity, concurrency, lease, timeout int
}

func loadRuns() (runConfig, error) {
	c := runConfig{queueTimeout: 300, eventLimit: 2000, eventTTL: 86400, perUser: 3, capacity: 100, concurrency: 2, lease: 60, timeout: 600}
	if v, ok := os.LookupEnv("CHAT_RUNS_ENABLED"); ok {
		b, e := strconv.ParseBool(v)
		if e != nil {
			return c, errors.New("invalid CHAT_RUNS_ENABLED")
		}
		c.enabled = b
	}
	for _, x := range []struct {
		name     string
		p        *int
		min, max int
	}{
		{"RUN_QUEUE_TIMEOUT", &c.queueTimeout, 10, 86400}, {"RUN_EVENT_LIMIT", &c.eventLimit, 100, 100000}, {"RUN_EVENT_TTL", &c.eventTTL, 60, 2592000},
		{"CHAT_RUNS_PER_USER", &c.perUser, 1, 100000}, {"CHAT_RUNS_CAPACITY", &c.capacity, 1, 1000000},
		{"RUN_WORKER_CONCURRENCY", &c.concurrency, 1, 16}, {"RUN_LEASE_SECONDS", &c.lease, 30, 86400}, {"RUN_TIMEOUT", &c.timeout, 10, 86400},
	} {
		if v, ok := os.LookupEnv(x.name); ok {
			n, e := strconv.Atoi(v)
			if e != nil || n < x.min || n > x.max {
				return c, fmt.Errorf("invalid %s", x.name)
			}
			*x.p = n
		}
	}
	return c, nil
}

type claimedRun struct {
	id, uid, sid, reply, worker, input string
	attempt                            int
}
type runOutput struct {
	Text       string  `json:"result_text"`
	Structured *string `json:"structured_json"`
}

func claimRun(ctx context.Context, db *sql.DB, worker string, lease, queueTimeout int) (claimedRun, error) {
	return claimEligibleRun(ctx, db, worker, lease, queueTimeout, nil)
}
func claimEligibleRun(ctx context.Context, db *sql.DB, worker string, lease, queueTimeout int, only chatProviders) (claimedRun, error) {
	j := claimedRun{worker: worker}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return j, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT id,user_id,session_id,assistant_message_id,attempt,input_json FROM chat_runs
 WHERE status='queued' AND cancel_requested=0 AND (? OR (? AND input_json->>'$.agent_type'='jd') OR
 (? AND input_json->>'$.agent_type'='resume') OR (? AND input_json->>'$.agent_type'='interview')) AND created_at>NOW(6)-INTERVAL ? SECOND ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, only == nil, only["jd"] != nil, only["resume"] != nil, only["interview"] != nil, queueTimeout).Scan(&j.id, &j.uid, &j.sid, &j.reply, &j.attempt, &j.input)
	if err != nil {
		return j, err
	}
	j.attempt++
	_, err = tx.ExecContext(ctx, "UPDATE chat_runs SET status='running',worker_id=?,attempt=?,lease_until=UNIX_TIMESTAMP()+? WHERE id=?", worker, j.attempt, lease, j.id)
	if err != nil {
		return j, err
	}
	return j, tx.Commit()
}

const ownsRun = " WHERE id=? AND worker_id=? AND attempt=? AND status='running' AND lease_until>UNIX_TIMESTAMP()"

var lostRun = errors.New("worker lost ownership")

func oneWrite(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return lostRun
	}
	return nil
}

func completeRun(ctx context.Context, db *sql.DB, j claimedRun, out runOutput, code string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = lockChat(ctx, tx, j.uid, j.sid); err != nil {
		return err
	}
	var cancelled bool
	err = tx.QueryRowContext(ctx, "SELECT cancel_requested FROM chat_runs"+ownsRun+" FOR UPDATE", j.id, j.worker, j.attempt).Scan(&cancelled)
	if errors.Is(err, sql.ErrNoRows) {
		return lostRun
	}
	if err != nil {
		return err
	}
	if cancelled {
		if out.Structured != nil {
			var meta struct {
				End bool `json:"end_interview"`
			}
			if json.Unmarshal([]byte(j.input), &meta) == nil && meta.End {
				out.Text = ""
			}
		}
		out.Structured = nil
		code = ""
	}
	if err = finishChatTurn(ctx, tx, j.uid, j.sid, j.reply, out.Text); err != nil {
		return err
	}
	status := "succeeded"
	if code != "" {
		status = "failed"
	}
	if cancelled {
		status = "cancelled"
	}
	if err = oneWrite(tx.ExecContext(ctx, `UPDATE chat_runs SET status=?,phase=IF(?='succeeded','saving',phase),result_text=?,structured_json=?,error_code=NULLIF(?,''),lease_until=NULL`+ownsRun, status, status, out.Text, out.Structured, code, j.id, j.worker, j.attempt)); err != nil {
		return err
	}
	if status == "succeeded" && out.Structured != nil {
		var meta struct {
			Agent string `json:"agent_type"`
			End   bool   `json:"end_interview"`
		}
		if err = json.Unmarshal([]byte(j.input), &meta); err != nil {
			return err
		}
		if meta.Agent == "jd" {
			_, err = tx.ExecContext(ctx, "UPDATE chat_sessions SET jd_content=? WHERE id=? AND user_id=?", out.Structured, j.sid, j.uid)
		} else if meta.Agent == "interview" && meta.End {
			_, err = tx.ExecContext(ctx, "UPDATE chat_sessions SET feedback=?,status='completed' WHERE id=? AND user_id=?", out.Structured, j.sid, j.uid)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type runExecutor func(context.Context, string, emitText) (runOutput, error)

// The executor receives private snapshots. Keep the adapter local and reject redirects.
func localExecutor(endpoint string) (runExecutor, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") || u.Port() == "" {
		return nil, errors.New("RUN_EXECUTOR_URL must be an HTTP loopback endpoint with an explicit port")
	}
	client := http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, input string, emit emitText) (runOutput, error) {
		var out runOutput
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(input))
		if err != nil {
			return out, err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return out, err
		}
		defer res.Body.Close()
		invalid := errors.New("invalid executor response")
		if res.StatusCode != 200 {
			return out, invalid
		}
		if strings.EqualFold(strings.TrimSpace(strings.SplitN(res.Header.Get("Content-Type"), ";", 2)[0]), "application/x-ndjson") {
			return readExecutorStream(res.Body, emit)
		}
		buf, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
		if err != nil || len(buf) > 2<<20 || json.Unmarshal(buf, &out) != nil || strings.TrimSpace(out.Text) == "" || len([]rune(out.Text)) > 100000 {
			return runOutput{}, invalid
		}
		if out.Structured != nil && !json.Valid([]byte(*out.Structured)) {
			return runOutput{}, invalid
		}
		return out, nil
	}, nil
}

func executeRun(db *sql.DB, c runConfig, j claimedRun, exec runExecutor) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(c.timeout)*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	type result struct {
		out runOutput
		err error
	}
	var input chatSnapshot
	if len(c.providers) > 0 && json.Unmarshal([]byte(j.input), &input) != nil {
		return completeRun(ctx, db, j, runOutput{}, "invalid_snapshot")
	}
	provider := c.providers[input.Agent]
	native := provider != nil
	evaluating := native && input.Agent == "interview" && input.EndInterview
	extracting := false
	done := make(chan result, 1)
	var mu sync.Mutex
	var partial strings.Builder
	snapshot := func() string { mu.Lock(); defer mu.Unlock(); return partial.String() }
	go func() {
		if !canExecuteFiles(j.input) {
			done <- result{err: unverifiedModel}
			return
		}
		if evaluating {
			if err := enterRunPhase(ctx, db, c, j, "feedback", ""); err != nil {
				done <- result{err: err}
				return
			}
			out, e := provider.feedback(ctx, input)
			done <- result{out, e}
			return
		}
		publish := streamProgress(ctx, c.events, j)
		if ctx.Err() != nil {
			return
		}
		emit := func(token string) {
			if ctx.Err() != nil {
				return
			}
			mu.Lock()
			partial.WriteString(token)
			mu.Unlock()
			publish(token)
		}
		var out runOutput
		var e error
		switch {
		case native:
			out, e = provider.analyze(ctx, input, emit)
		case exec != nil:
			out, e = exec(ctx, j.input, emit)
		default:
			e = errProviderResponse
		}
		done <- result{out, e}
	}()
	var out runOutput
	code := ""
loop:
	for {
		select {
		case <-ticker.C:
			beat, stop := context.WithTimeout(context.Background(), 4*time.Second)
			cancelled, err := checkpoint(beat, db, j, c.lease, snapshot())
			stop()
			if err != nil {
				return err
			}
			if cancelled {
				cancel()
				out.Text = snapshot()
				break loop
			}
		case <-ctx.Done():
			code = "run_timeout"
			break loop
		case r := <-done:
			if ctx.Err() != nil {
				code = "run_timeout"
			} else if r.err != nil {
				code = "executor_error"
				if native {
					code = "analysis_failed"
				}
			} else if native && input.Agent == "jd" && !extracting && input.Request.Mode != "followup" {
				out = r.out
				if err := enterRunPhase(ctx, db, c, j, "structured", out.Text); err != nil {
					if ctx.Err() != nil {
						code = "run_timeout"
						break loop
					}
					if errors.Is(err, errPhaseStopped) {
						break loop
					}
					return err
				}
				extracting = true
				go func(text string) {
					if !canExecuteFiles(j.input) {
						done <- result{err: unverifiedModel}
						return
					}
					structured, e := provider.extract(ctx, input)
					done <- result{runOutput{text, &structured}, e}
				}(out.Text)
				continue
			} else {
				out = r.out
			}
			break loop
		}
	}
	cancel()
	if code != "" {
		if evaluating {
			code = "feedback_failed"
		} else if extracting {
			code = "structured_failed"
		}
		out.Text = snapshot()
	}
	save, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := retryWrite(save, func() error { return completeRun(save, db, j, out, code) }); err != nil {
		return err
	}
	if c.events != nil {
		v, err := readRun(save, db, j.uid, "id=?", j.id)
		if err == nil && v.Attempt == j.attempt {
			_ = c.events.publish(save, v, terminalName(v.Status), v)
		}
	}
	return nil
}

func runWorker(ctx context.Context, db *sql.DB, c runConfig, exec runExecutor) {
	// Without a local fallback, claim only the explicitly enabled agent types.
	var only chatProviders
	if exec == nil {
		only = c.providers
	}

	var wg sync.WaitGroup
	wg.Go(func() { watchRuns(ctx, db, c) })
	for range c.concurrency {
		wg.Go(func() {
			worker := newID()
			for ctx.Err() == nil {
				poll, cancel := context.WithTimeout(ctx, 5*time.Second)
				j, err := claimEligibleRun(poll, db, worker, c.lease, c.queueTimeout, only)
				cancel()
				if err == nil {
					if executeRun(db, c, j, exec) != nil {
						log.Print("run persistence or lease failure")
					}
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
					log.Print("run claim failed")
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(300 * time.Millisecond):
				}
			}
		})
	}
	wg.Wait()
}
func canExecuteFiles(input string) bool {
	var v struct {
		Model    string `json:"verified_model"`
		Endpoint string `json:"verified_endpoint"`
		Usage    *struct {
			Input  int `json:"estimated_input_tokens"`
			Output int `json:"reserved_output_tokens"`
		} `json:"attachment_usage"`
		Extraction *modelBudget `json:"attachment_extraction"`
	}
	if json.Unmarshal([]byte(input), &v) != nil {
		return false
	}
	if v.Usage == nil && v.Extraction == nil {
		return true
	}
	b, total, ok := verifiedBudget()
	if !ok {
		return false
	}
	valid := func(model, endpoint string, in, out int) bool {
		return b.Model == model && b.Endpoint == endpoint && out == b.Output && in > 0 && in <= total-out
	}
	if v.Usage != nil && !valid(v.Model, v.Endpoint, v.Usage.Input, v.Usage.Output) {
		return false
	}
	e := v.Extraction
	return e == nil || valid(e.Model, e.Endpoint, e.Input, e.Output)
}

var errPhaseStopped = errors.New("run phase stopped")

// Check cancellation and lease ownership before starting a non-streaming call.
func enterRunPhase(ctx context.Context, db *sql.DB, c runConfig, j claimedRun, phase, text string) error {
	save, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	cancelled, err := checkpoint(save, db, j, c.lease, text)
	if err != nil {
		return err
	}
	if cancelled {
		return errPhaseStopped
	}
	res, err := db.ExecContext(save, "UPDATE chat_runs SET phase=?"+ownsRun+" AND cancel_requested=0", phase, j.id, j.worker, j.attempt)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errPhaseStopped
	}
	if c.events != nil {
		v := runView{ID: j.id, Session: j.sid, Assistant: j.reply, Status: "running", Phase: phase, Result: text, Attempt: j.attempt}
		_ = c.events.publish(ctx, v, "status", map[string]string{"phase": v.Phase})
	}
	return nil
}
