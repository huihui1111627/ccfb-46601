package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"

	"clockmerge/internal/rdb"
)

// Server 把 rdb 引擎包成 HTTP 接口，并托管演示网页。
type Server struct {
	db      *rdb.DB
	mu      atomic.Int64 // 给网页"串行执行"按钮做全局串行化
	content []byte
}

func New(db *rdb.DB, indexHTML []byte) *Server {
	return &Server{db: db, content: indexHTML}
}

type execRequest struct {
	SQL     string `json:"sql"`
	Session string `json:"session"`
	DryRun  bool   `json:"dryRun"`
	Serial  bool   `json:"serial"` // 网页端可选：强制全局串行，模拟单连接
}

func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/exec", s.handleExec)
	mux.HandleFunc("/api/tables", s.handleTables)
	mux.HandleFunc("/api/reset", s.handleReset)
	mux.HandleFunc("/api/events", s.handleEvents)
	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(s.content)
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req execRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.Session == "" {
		req.Session = "web"
	}
	if req.Serial {
		s.mu.Add(1)
		defer s.mu.Add(-1)
	}
	results, err := s.db.Exec(req.Session, req.SQL, req.DryRun)
	resp := map[string]any{
		"results": results,
		"tables":  s.db.AllSnapshots(),
	}
	if err != nil {
		resp["fatal"] = errMessage(err)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleTables(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"tables": s.db.AllSnapshots()})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	s.db.Reset()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleEvents 用 Server-Sent Events 推送锁等待/冲突/决策事件，
// 网页上并发跑语句时能实时看到谁在等锁、谁撞了冲突。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	id, ch := s.db.Bus().Subscribe()
	defer s.db.Bus().Unsubscribe(id)

	// 连接建立先发一条，方便前端确认链路。
	fmt.Fprintf(w, "event: ready\ndata: {}\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			payload, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", payload)
			flusher.Flush()
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
