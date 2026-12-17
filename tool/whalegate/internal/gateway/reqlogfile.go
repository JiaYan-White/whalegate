package gateway

// reqlogfile.go persists finished requests to <session_dir>/requests.jsonl.
//
// The file is written from every request goroutine, and a naive
// "append, then rewrite when too big" pair loses records: a rewrite
// (read + write .tmp + rename) that runs between another goroutine's open and
// write drops that write, and two goroutines can both decide to rewrite. So
// appends and trims are serialised: one mutex for the file, and the size check
// is throttled to every requestLogCheckEvery appends.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	reqLogFileName  = "requests.jsonl"
	reqLogMaxBytes  = 8 << 20
	reqLogKeepLines = 20000
	// reqLogCheckEvery is how many appends pass before the file size is
	// stat'ed again; stat on every request is wasted work at 8 MiB.
	reqLogCheckEvery = 64
)

// requestLogFile is the serialised writer for requests.jsonl.
type requestLogFile struct {
	mu    sync.Mutex
	path  string
	since int // appends since the last size check
}

func newRequestLogFile(dir string) *requestLogFile {
	if dir == "" {
		return nil
	}
	return &requestLogFile{path: filepath.Join(dir, reqLogFileName)}
}

// append writes one record and trims the file when it has grown too large.
func (l *requestLogFile) append(rec RequestRecord) {
	if l == nil {
		return
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	data = append(data, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(data)
	_ = f.Close()
	l.since++
	if l.since < reqLogCheckEvery && l.since != 1 {
		return
	}
	l.since = 0
	l.trimLocked()
}

// trimLocked keeps the newest records once the file passes reqLogMaxBytes. It
// holds l.mu, so no append can land between the read and the rename.
func (l *requestLogFile) trimLocked() {
	info, err := os.Stat(l.path)
	if err != nil || info.Size() < reqLogMaxBytes {
		return
	}
	raw, err := os.ReadFile(l.path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) <= reqLogKeepLines {
		return
	}
	lines = lines[len(lines)-reqLogKeepLines:]
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, l.path); err != nil {
		_ = os.Remove(tmp)
	}
}
