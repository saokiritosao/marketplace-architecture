package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type HTTPServer struct {
	Store    *Store
	Provider *DemoProvider
}

func writeJSON(w http.ResponseWriter, code int, value interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *HTTPServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/notifications", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		defer r.Body.Close()
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid JSON or request too large"})
			return
		}
		n, duplicate, err := s.Store.Create(req)
		if errors.Is(err, ErrConflict) {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			if Validate(req) != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, 503, map[string]string{"error": "durable journal unavailable"})
			}
			return
		}
		code := http.StatusAccepted
		if duplicate {
			code = http.StatusOK
		}
		writeJSON(w, code, map[string]interface{}{"notification_id": n.ID, "status": n.Status, "idempotent_replay": duplicate, "status_url": "/v1/notifications/" + n.ID})
	})
	mux.HandleFunc("GET /v1/notifications/{id}", func(w http.ResponseWriter, r *http.Request) {
		n, ok := s.Store.Get(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, 200, n)
	})
	mux.HandleFunc("PUT /v1/preferences/{user}", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		defer r.Body.Close()
		p := DefaultPreferences(r.PathValue("user"))
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
			return
		}
		p.UserID = r.PathValue("user")
		if err := s.Store.SetPreferences(p); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, p)
	})
	mux.HandleFunc("GET /v1/preferences/{user}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.Store.GetPreferences(r.PathValue("user")))
	})
	mux.HandleFunc("PUT /demo/providers/{channel}/{mode}", func(w http.ResponseWriter, r *http.Request) {
		ch := Channel(strings.ToUpper(r.PathValue("channel")))
		if ch != Push && ch != SMS && ch != Email || !s.Provider.SetMode(ch, r.PathValue("mode")) {
			writeJSON(w, 400, map[string]string{"error": "invalid channel/mode"})
			return
		}
		writeJSON(w, 200, map[string]string{"channel": string(ch), "mode": r.PathValue("mode")})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		s.Store.mu.Lock()
		statuses := map[string]int{}
		for _, n := range s.Store.byID {
			statuses[n.Status]++
		}
		s.Store.mu.Unlock()
		for _, status := range []string{Queued, Sending, Retry, Unknown, Accepted, Failed, Expired, Suppressed} {
			fmt.Fprintf(w, "notification_count{status=%q} %d\n", status, statuses[status])
		}
		fmt.Fprintf(w, "notification_demo_timestamp_seconds %d\n", time.Now().Unix())
	})
	return mux
}
