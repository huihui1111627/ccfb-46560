// Package wal implements the append-only persistence log: one JSON record
// per committed top-level statement. Replaying the log rebuilds the in-memory
// database (triggers re-fire deterministically).
package wal

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

type record struct {
	SQL string `json:"sql"`
}

// Log is an append-only JSONL WAL.
type Log struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

// Open opens (creating if needed) the WAL file in dir.
func Open(dir string) (*Log, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "wal.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Log{f: f, path: path}, nil
}

// AppendSQL appends one committed statement and flushes it to disk.
func (l *Log) AppendSQL(sql string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, err := json.Marshal(record{SQL: sql})
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := l.f.Write(b); err != nil {
		return err
	}
	return l.f.Sync()
}

func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}

func (l *Log) Path() string { return l.path }

// ReadRecords reads all statement texts from a WAL file.
func ReadRecords(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec record
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, &ReadError{Line: lineNo, Err: err}
		}
		out = append(out, rec.SQL)
	}
	return out, sc.Err()
}

// ReadError marks a corrupt WAL line.
type ReadError struct {
	Line int
	Err  error
}

func (e *ReadError) Error() string { return "WAL 第 " + itoa(e.Line) + " 行损坏: " + e.Err.Error() }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
