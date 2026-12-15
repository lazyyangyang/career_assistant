package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/go-sql-driver/mysql"
)

type pinger interface{ PingContext(context.Context) error }

func status(w http.ResponseWriter, code int, value string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": value})
}

func routes(db pinger, register http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		status(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /api/ready", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if db.PingContext(ctx) != nil {
			status(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		status(w, http.StatusOK, "ready")
	})
	mux.Handle("POST /api/auth/register", register)
	return mux
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--attachment-parse" {
		// Bound a child even if the supervising worker exits unexpectedly.
		time.AfterFunc(120*time.Second, func() { os.Exit(2) })
		if limitParser() != nil || emitDocument(os.Stdin, os.Args[2], os.Stdout) != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--resume-pdf" {
		if extractPDF() != nil {
			os.Exit(1)
		}
		return
	}
	cfg, err := mysql.ParseDSN(os.Getenv("MYSQL_DSN"))
	if err != nil || cfg.DBName == "" || cfg.User == "" {
		log.Fatal("MYSQL_DSN must specify a MySQL user and database")
	}
	cfg.Timeout = 2 * time.Second
	cfg.ParseTime = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		log.Fatal("invalid MySQL configuration")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	if len(os.Args) >= 2 && os.Args[1] == "--maintain-attachments" {
		if err := maintenanceCommand(db, cfg.Addr+"/"+cfg.DBName, os.Args[2:], os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(3)
	db.SetConnMaxLifetime(3 * time.Minute)
	if len(os.Args) == 2 && os.Args[1] == "--interview-index-worker" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		worker, err := loadIndexWorker(ctx, db)
		if err != nil {
			log.Fatal(err)
		}
		worker.run(ctx)
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--attachment-worker" {
		files, err := loadAttachments()
		if err != nil {
			log.Fatal(err)
		}
		if files == nil {
			log.Fatal("CHAT_ATTACHMENTS_ENABLED must be true")
		}
		defer files.store.root.Close()
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		runFileWorker(ctx, db, files)
		return
	}
	runs, err := loadRuns()
	if err != nil {
		log.Fatal(err)
	}
	runs.events, err = openEvents(runs)
	if err != nil {
		log.Fatal(err)
	}
	if runs.events != nil {
		defer runs.events.db.Close()
	}
	if len(os.Args) == 2 && os.Args[1] == "--worker" {
		if !runs.enabled {
			log.Fatal("CHAT_RUNS_ENABLED must be true")
		}
		runs.providers = make(chatProviders)
		for agent, variable := range map[string]string{"jd": "JD_EXECUTOR", "resume": "RESUME_EXECUTOR", "interview": "INTERVIEW_EXECUTOR"} {
			provider, e := loadChatProvider(variable)
			if e != nil {
				log.Fatal(e)
			}
			if provider != nil {
				runs.providers[agent] = provider
			}
		}
		var execute runExecutor
		if len(runs.providers) == 0 || os.Getenv("RUN_EXECUTOR_URL") != "" {
			execute, err = localExecutor(os.Getenv("RUN_EXECUTOR_URL"))
		}
		if err != nil {
			log.Fatal(err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		runWorker(ctx, db, runs, execute)
		return
	}
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	auth, err := loadAuth()
	if err != nil {
		log.Fatal(err)
	}
	files, err := loadAttachments()
	if err != nil {
		log.Fatal(err)
	}
	if files != nil {
		defer files.store.root.Close()
	}
	server := http.Server{Addr: addr, Handler: appRoutes(db, auth, runs, files), ReadTimeout: 5 * time.Second, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("listening on %s", addr)
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
