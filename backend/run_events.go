package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"time"

	"github.com/redis/go-redis/v9"
)

type runEvents struct {
	db         *redis.Client
	prefix     string
	limit, ttl int
}

func openEvents(c runConfig) (*runEvents, error) {
	endpoint := os.Getenv("REDIS_URL")
	if endpoint == "" && !c.enabled {
		return nil, nil
	}
	if endpoint == "" {
		endpoint = "redis://127.0.0.1:6379/0"
	}
	opt, err := redis.ParseURL(endpoint)
	if err != nil {
		return nil, errors.New("invalid REDIS_URL")
	}
	opt.MaxRetries = -1
	opt.ContextTimeoutEnabled = true
	opt.DialTimeout = time.Second
	opt.ReadTimeout = 2 * time.Second
	opt.WriteTimeout = time.Second
	env := os.Getenv("RUN_ENVIRONMENT")
	if env == "" {
		env = "development"
	}
	if !regexp.MustCompile("^[a-zA-Z0-9_.-]{1,64}$").MatchString(env) {
		return nil, errors.New("invalid RUN_ENVIRONMENT")
	}
	return &runEvents{redis.NewClient(opt), "ai-career:" + env + ":run:", c.eventLimit, c.eventTTL}, nil
}
func (e *runEvents) keys(id string) []string {
	base := e.prefix + "{" + id + "}"
	return []string{base + ":snapshot", base + ":events"}
}

// Link each delta to the preceding snapshot so a trimmed stream cannot silently
// drop text. Never let an older attempt overwrite a newer snapshot.
var publishEvent = redis.NewScript(`
local prior=redis.call('HGET',KEYS[1],'attempt')
if prior and tonumber(prior)>tonumber(ARGV[1]) then return 0 end
if prior==ARGV[1] and redis.call('HGET',KEYS[1],'terminal')=='1' then return 0 end
local prev=redis.call('HGET',KEYS[1],'cursor') or '0-0'
if prior~=ARGV[1] then prev='0-0' end
local id=redis.call('XADD',KEYS[2],'MAXLEN','=',ARGV[5],'*','event',ARGV[2],'data',ARGV[3],'prev',prev,'attempt',ARGV[1])
redis.call('HSET',KEYS[1],'attempt',ARGV[1],'data',ARGV[4],'cursor',id,'terminal',ARGV[7])
redis.call('EXPIRE',KEYS[1],ARGV[6])
redis.call('EXPIRE',KEYS[2],ARGV[6])
return 1`)

func (e *runEvents) publish(ctx context.Context, v runView, name string, data any) error {
	snap, err := json.Marshal(v)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	ttl := e.ttl
	if v.Status == "running" {
		ttl = max(ttl, 86400)
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	n, err := publishEvent.Run(ctx, e.db, e.keys(v.ID), v.Attempt, name, string(payload), string(snap), e.limit, ttl, v.Status != "running").Int()
	if err != nil {
		return err
	}
	if n != 1 {
		return lostRun
	}
	return nil
}

func (e *runEvents) snapshot(ctx context.Context, v runView) (runView, string, error) {
	m, err := e.db.HGetAll(ctx, e.keys(v.ID)[0]).Result()
	if err != nil {
		return v, "", err
	}
	if len(m) == 0 {
		return v, "0-0", nil
	}
	var current runView
	if json.Unmarshal([]byte(m["data"]), &current) != nil || current.ID != v.ID || current.Session != v.Session || !validCursor(m["cursor"]) {
		return v, "", errors.New("invalid snapshot")
	}
	if current.Attempt != v.Attempt {
		return v, "0-0", nil
	}
	current.Cancel = v.Cancel
	return current, m["cursor"], nil
}

func (e *runEvents) read(ctx context.Context, id, cursor string) ([]redis.XMessage, error) {
	streams, err := e.db.XRead(ctx, &redis.XReadArgs{Streams: []string{e.keys(id)[1], cursor}, Count: 100, Block: time.Second}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil || len(streams) == 0 {
		return nil, err
	}
	return streams[0].Messages, nil
}

func terminalName(status string) string {
	if status == "succeeded" {
		return "completed"
	}
	return status
}
