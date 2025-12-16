package main

import (
"context"
"encoding/json"
"io"
"log"
"net/http"
"os"
"time"

"github.com/jackc/pgx/v5/pgxpool"
)

type idResp struct {
	ID int64 `json:"id"`
}

func main() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL is required")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	ctx := context.Background()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	defer pool.Close()

	// Quick startup check
	{
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := pool.Ping(cctx); err != nil {
			log.Fatalf("db ping: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/ingest", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Limit body to avoid accidental huge writes
		body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20)) // 2 MiB
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		if len(body) == 0 || !json.Valid(body) {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}

		ts := extractTSOrNow(body)

		// Insert JSON as jsonb. We cast server-side: $2::jsonb
		var id int64
		ctxIns, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		err = pool.QueryRow(
			ctxIns,
			`INSERT INTO sensor_log (ts, payload) VALUES ($1, $2::jsonb) RETURNING id`,
			ts,
			body,
		).Scan(&id)
		if err != nil {
			log.Printf("insert failed: %v", err)
			http.Error(w, "db insert failed", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(idResp{ID: id})
	})

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("listening on :%s", port)
	log.Fatal(srv.ListenAndServe())
}

// Tries to read {"ts":"RFC3339"} from the payload (your LogLine format).
// If missing/invalid, uses current time.
func extractTSOrNow(body []byte) time.Time {
	var tmp struct {
		TS string `json:"ts"`
	}
	if err := json.Unmarshal(body, &tmp); err == nil && tmp.TS != "" {
		if t, err := time.Parse(time.RFC3339, tmp.TS); err == nil {
			return t
		}
	}
	return time.Now().UTC()
}

