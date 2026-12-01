// Package web serves the trigger-chain console: JSON API plus the embedded
// single-page UI.
package web

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"triggerdb/internal/demo"
	"triggerdb/internal/engine"
	"triggerdb/internal/model"
	"triggerdb/internal/wal"
)

//go:embed assets/index.html assets/app.js assets/style.css
var assets embed.FS

// Server wires the engine, WAL and HTTP routes.
type Server struct {
	db      *engine.DB
	wal     *wal.Log
	dataDir string
	runMu   sync.Mutex // serializes script execution vs reset
	mux     *http.ServeMux
}

func New(db *engine.DB, wl *wal.Log, dataDir string) *Server {
	s := &Server{db: db, wal: wl, dataDir: dataDir, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("POST /api/script", s.handleScript)
	s.mux.HandleFunc("POST /api/config", s.handleConfig)
	s.mux.HandleFunc("POST /api/reset", s.handleReset)
	s.mux.HandleFunc("GET /api/wal", s.handleWAL)

	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		panic(err)
	}
	s.mux.Handle("GET /", http.FileServer(http.FS(sub)))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.db.State())
}

type scriptReq struct {
	SQL    string        `json:"sql"`
	Config *model.Config `json:"config"`
}

type scriptResp struct {
	Results []*engine.Result `json:"results"`
	State   engine.StateDTO  `json:"state"`
}

func (s *Server) handleScript(w http.ResponseWriter, r *http.Request) {
	var req scriptReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if req.SQL == "" {
		writeErr(w, 400, "sql 为空")
		return
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if req.Config != nil {
		s.db.SetConfig(*req.Config)
	}
	results := s.db.ExecuteScript(req.SQL)
	writeJSON(w, 200, scriptResp{Results: results, State: s.db.State()})
}

type configReq struct {
	Config model.Config `json:"config"`
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	var req configReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.db.SetConfig(req.Config)
	writeJSON(w, 200, s.db.State())
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	s.runMu.Lock()
	defer s.runMu.Unlock()

	if s.wal != nil {
		_ = s.wal.Close()
	}
	logPath := filepath.Join(s.dataDir, "wal.log")
	_ = os.Remove(logPath)
	wl, err := wal.Open(s.dataDir)
	if err != nil {
		writeErr(w, 500, "重建 WAL 失败: "+err.Error())
		return
	}
	s.wal = wl
	s.db.SetCommitLog(wl)
	s.db.ResetState()

	results := s.db.ExecuteScript(demo.SQL())
	for _, res := range results {
		if !res.OK {
			detail := res.ParseError
			if detail == "" && res.Error != nil {
				detail = res.Error.Message
			}
			writeErr(w, 500, "演示种子执行失败: "+res.SQL+" :: "+detail)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "state": s.db.State(), "seedStatements": len(results)})
}

func (s *Server) handleWAL(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.dataDir, "wal.log")
	recs, err := wal.ReadRecords(path)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type rec struct {
		Seq int    `json:"seq"`
		SQL string `json:"sql"`
	}
	out := make([]rec, 0, len(recs))
	for i, sql := range recs {
		out = append(out, rec{Seq: i + 1, SQL: sql})
	}
	writeJSON(w, 200, map[string]any{"path": path, "records": out})
}
