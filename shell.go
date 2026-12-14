package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Persistent per-browser shell sessions for the in-pod shell (/shell).
//
// Each browser gets one long-lived shell process keyed by a cookie, so cd,
// export and shell variables persist between commands. The shell reads commands
// on its stdin; after each command we inject a printf of a random end-marker and
// $?, then read output up to that marker — that is how one request's output is
// delimited and the exit status read without a PTY.
//
// Trade-off vs a real terminal: no TTY, so full-screen programs (top, vim) and
// a command that blocks on stdin do not work; such a command trips the
// per-command timeout and the session is killed.

const (
	shellIdleTimeout = 10 * time.Minute
	shellCmdTimeout  = 60 * time.Second
	shellOutputCap   = 256 << 10 // 256 KiB per command
	shellCookie      = "hg_shsid"
)

type shellManager struct {
	mu        sync.Mutex
	sessions  map[string]*shellSession
	shellArgv []string
}

func newShellManager(shellArgv []string) *shellManager {
	m := &shellManager{sessions: map[string]*shellSession{}, shellArgv: shellArgv}
	go m.reap()
	return m
}

// session returns the live session for id, starting one if needed.
func (m *shellManager) session(id string) (*shellSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[id]; ok && !s.isDead() {
		return s, nil
	}
	s, err := startShell(m.shellArgv)
	if err != nil {
		return nil, err
	}
	m.sessions[id] = s
	return s, nil
}

// reap kills idle or dead sessions so shells do not pile up.
func (m *shellManager) reap() {
	for range time.Tick(time.Minute) {
		m.mu.Lock()
		for id, s := range m.sessions {
			if s.isDead() || s.idleFor() > shellIdleTimeout {
				s.kill()
				delete(m.sessions, id)
			}
		}
		m.mu.Unlock()
	}
}

type shellSession struct {
	mu      sync.Mutex // one command at a time; also guards lastUse/dead
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan string // readLoop (sole sender) -> run (sole receiver)
	lastUse time.Time
	dead    bool
}

func startShell(argv []string) (*shellSession, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = os.Environ()
	// Own process group, so killing the session takes the whole child tree.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw // merge streams in call order
	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		return nil, err
	}
	pw.Close() // parent's copy; the child keeps its own
	s := &shellSession{cmd: cmd, stdin: stdin, lines: make(chan string, 512), lastUse: time.Now()}
	go s.readLoop(pr)
	return s, nil
}

func (s *shellSession) readLoop(pr io.ReadCloser) {
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		s.lines <- sc.Text()
	}
	pr.Close()
	close(s.lines) // unblocks a run() waiting on a line
	s.mu.Lock()
	s.dead = true
	s.mu.Unlock()
}

func (s *shellSession) isDead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dead
}

func (s *shellSession) idleFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.lastUse)
}

func (s *shellSession) killLocked() {
	if !s.dead && s.cmd.Process != nil {
		_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	}
	s.dead = true
}

func (s *shellSession) kill() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killLocked()
}

// run executes one command line in the session and writes its output to w,
// ending with an "--- exit status N ---" line.
func (s *shellSession) run(w io.Writer, cmdline string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		fmt.Fprint(w, "--- the shell session has ended; reload the page to start a new one ---\n")
		return
	}
	s.lastUse = time.Now()

	marker := "__HGEND_" + randHex(8) + "__"
	if _, err := io.WriteString(s.stdin, cmdline+"\n"); err != nil {
		s.killLocked()
		fmt.Fprintf(w, "--- shell write failed: %v ---\n", err)
		return
	}
	// After the command, print the marker and its exit status on their own line.
	io.WriteString(s.stdin, "printf '\\n"+marker+"%s\\n' \"$?\"\n")

	flusher, _ := w.(http.Flusher)
	timer := time.NewTimer(shellCmdTimeout)
	defer timer.Stop()
	var written int64
	truncated := false
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				s.dead = true
				fmt.Fprint(w, "\n--- the shell exited; reload the page to start a new session ---\n")
				return
			}
			if i := strings.Index(line, marker); i >= 0 {
				if i > 0 && !truncated {
					w.Write([]byte(line[:i]))
				}
				code := strings.TrimSpace(line[i+len(marker):])
				fmt.Fprintf(w, "\n--- exit status %s ---\n", code)
				if flusher != nil {
					flusher.Flush()
				}
				s.lastUse = time.Now()
				return
			}
			if truncated {
				continue // keep draining until the marker so the session stays usable
			}
			b := []byte(line + "\n")
			if written+int64(len(b)) > shellOutputCap {
				b = b[:shellOutputCap-written]
				truncated = true
			}
			w.Write(b)
			written += int64(len(b))
			if truncated {
				fmt.Fprintf(w, "\n--- output truncated at %d bytes ---\n", shellOutputCap)
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-timer.C:
			s.killLocked()
			fmt.Fprintf(w, "\n--- no response after %s; session killed (a command may have blocked on stdin) ---\n", shellCmdTimeout)
			return
		}
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// shellID reads the session cookie, or mints one and sets it.
func shellID(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(shellCookie); err == nil && len(c.Value) >= 8 {
		return c.Value
	}
	id := randHex(16)
	http.SetCookie(w, &http.Cookie{
		Name:     shellCookie,
		Value:    id,
		Path:     "/shell",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	return id
}
