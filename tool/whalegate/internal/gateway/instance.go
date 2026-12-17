package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// instance.go implements the single-instance lock and the "already running"
// handoff.
//
// Two copies of the exe reading the same config would fight over one port (the
// second takes a fallback port), one vault and one OAuth token chain that only
// tolerates a single process. A desktop launch therefore takes an exclusive
// lock in the config directory first. When the lock is already held, the new
// process asks the running one for its console URL over loopback and opens
// that instead of starting a second gateway.
//
// The lock is an OS file lock (see instance_*.go): closing the process, or
// crashing it, releases the lock, so a stale file never blocks a later launch.

// errAlreadyRunning reports that another process holds the instance lock. The
// carrying InstanceConflict names the running instance's console when known.
type errAlreadyRunning struct{ info instanceInfo }

func (e *errAlreadyRunning) Error() string {
	if e.info.ConsoleURL == "" {
		return "gateway: another whalegate instance is already running"
	}
	return "gateway: another whalegate instance is already running at " + e.info.ConsoleURL
}

// AsInstanceConflict returns the running instance details of err, when err
// reports that another instance owns the config directory.
func AsInstanceConflict(err error) (instanceInfo, bool) {
	var conflict *errAlreadyRunning
	if errors.As(err, &conflict) {
		return conflict.info, true
	}
	return instanceInfo{}, false
}

// instanceInfo is the metadata a gateway writes next to its lock (for
// diagnostics and crash reports). While a gateway runs on Windows its lock
// prevents the file from being read, so a second launch discovers the console
// URL by probing loopback instead.
type instanceInfo struct {
	PID        int       `json:"pid"`
	ConsoleURL string    `json:"console_url"`
	StartedAt  time.Time `json:"started_at"`
}

// lockFileName sits next to config.yaml, so "one instance per config" is the
// rule and a second config file can run its own gateway.
const lockFileName = "whalegate.lock"

// instanceLock holds the exclusive OS lock on <dir>/whalegate.lock.
type instanceLock struct {
	f    *os.File
	path string
}

// acquireInstanceLock takes the lock in dir. On contention it reads the running
// instance's info from the file and returns *errAlreadyRunning.
func acquireInstanceLock(dir string) (*instanceLock, error) {
	path := filepath.Join(dir, lockFileName)
	deadline := time.Now().Add(3 * time.Second)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("gateway: open instance lock: %w", err)
	}
	acquired, err := lockFileExclusive(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("gateway: lock instance file: %w", err)
	}
	// While another process holds the lock its file cannot be read on Windows
	// at all (ERROR_LOCK_VIOLATION), so waiting for an advertised URL is
	// pointless: retry briefly in case the holder is exiting right now, then
	// report it so the caller can probe the loopback ports instead.
	for !acquired && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		acquired, err = lockFileExclusive(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("gateway: lock instance file: %w", err)
		}
	}
	if !acquired {
		_ = f.Close()
		return nil, &errAlreadyRunning{info: readInstanceInfo(path)}
	}
	l := &instanceLock{f: f, path: path}
	if err := l.write(instanceInfo{PID: os.Getpid(), StartedAt: time.Now()}); err != nil {
		_ = l.Release()
		return nil, err
	}
	return l, nil
}

// Advertise records the console URL once the listener is bound.
func (l *instanceLock) Advertise(consoleURL string) error {
	if l == nil {
		return nil
	}
	return l.write(instanceInfo{PID: os.Getpid(), ConsoleURL: consoleURL, StartedAt: time.Now()})
}

func (l *instanceLock) write(info instanceInfo) error {
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	// The advertised URL is what the next launch opens, so it must reach the
	// disk before that launch can observe the lock as free.
	defer l.f.Sync()
	if err := l.f.Truncate(0); err != nil {
		return fmt.Errorf("gateway: write instance lock: %w", err)
	}
	if _, err := l.f.WriteAt(append(data, '\n'), 0); err != nil {
		return fmt.Errorf("gateway: write instance lock: %w", err)
	}
	return l.f.Sync()
}

// Release drops the lock. The file stays (it is just metadata) and the next
// launch reuses it.
func (l *instanceLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	unlockFile(l.f)
	err := l.f.Close()
	l.f = nil
	return err
}

func readInstanceInfo(path string) (info instanceInfo) {
	// The holder locks the first byte, so a plain open or read is refused on
	// Windows ("Device or resource busy"). Open the metadata and the data with
	// either read or write sharing, never both, which is what lets a waiter
	// read a file another process has locked.
	f, err := openShared(path)
	if err != nil {
		return instanceInfo{}
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			info = instanceInfo{}
		}
	}()
	raw, err := io.ReadAll(f)
	if err != nil {
		return instanceInfo{}
	}
	if json.Unmarshal(raw, &info) != nil {
		return instanceInfo{}
	}
	return info
}

// attachInstanceLock takes the lock for the server's config directory when it
// is known. A nil lock (no dir, or the lock could not be created on this
// platform) disables single-instance behaviour rather than failing startup.
func (s *Server) attachInstanceLock(dir string) error {
	if dir == "" {
		return nil
	}
	lock, err := acquireInstanceLock(dir)
	if err != nil {
		return err
	}
	s.instance = lock
	return nil
}

// CommonPorts are the loopback ports a whalegate instance is probed on when the
// configured port is busy and no lock file points at the running one.
var CommonPorts = []int{8787, 8788, 8789}

// AcquireInstanceLock takes the per-config-dir single-instance lock. A caller
// that receives an error should check AsInstanceConflict: when it reports one,
// another gateway owns this config and the right move is to open its console.
func (s *Server) AcquireInstanceLock(dir string) error {
	return s.attachInstanceLock(dir)
}

// ProbeRunningInstances is the exported form of the port scan used by a second
// launch to locate the gateway that holds the lock. It always includes self
// unless self is zero, because the running instance normally holds exactly the
// configured port.
func ProbeRunningInstances(ports []int, self int) []string {
	return probeRunningInstances(ports, self)
}

// probeRunningInstances finds a live gateway on the usual loopback ports and
// returns the first one that answers. It only trusts an answer whose Host is
// loopback, so no page or proxy can redirect the launch elsewhere.
func probeRunningInstances(ports []int, self int) []string {
	deadline := time.Now().Add(2 * time.Second)
	var found []string
	if self > 0 {
		ports = append([]int{self}, ports...)
	}
	for _, port := range ports {
		if port <= 0 {
			continue
		}
		if time.Now().After(deadline) {
			break
		}
		if url := probeInstance(port); url != "" {
			found = append(found, url)
		}
	}
	return found
}

func probeInstance(port int) string {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
	if err != nil {
		return ""
	}
	_ = conn.Close()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/api/state", nil)
	if err != nil {
		return ""
	}
	req.Host = addr
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var state struct {
		Version *string `json:"version"`
		Listen  string  `json:"listen"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&state); err != nil {
		return ""
	}
	// A gateway always reports both fields; anything else on the port is not us.
	if state.Version == nil || state.Listen == "" || !strings.Contains(state.Listen, fmt.Sprint(port)) {
		return ""
	}
	return "http://" + addr + "/console/"
}
