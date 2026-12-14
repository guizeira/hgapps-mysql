package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestResolveExec(t *testing.T) {
	if c := resolveExec(false, true); c.enabled {
		t.Error("exec must be off when not requested")
	}
	if c := resolveExec(true, false); c.enabled || c.reason == "" {
		t.Error("exec must refuse to run without a password")
	}
	if c := resolveExec(true, true); !c.enabled || len(c.shellArgv) == 0 {
		t.Fatalf("exec should be on with a shell: %+v", c)
	}
}

// appWithExec builds an app with exec forced on, bypassing the password guard,
// for handler tests.
func appWithExec(t *testing.T) *app {
	t.Helper()
	c := resolveExec(true, true)
	if !c.enabled {
		t.Skip("no shell available in the test environment")
	}
	return &app{hostname: "pod-1", authPass: "x", exec: c, shells: newShellManager(c.shellArgv), pages: loadPages()}
}

func postCmd(t *testing.T, a *app, cmd string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"cmd": {cmd}}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/shell", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	a.execRun(w, r)
	return w
}

func TestExecDisabledForbids(t *testing.T) {
	a := &app{hostname: "pod-1", pages: loadPages()} // exec zero value: disabled
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/shell", strings.NewReader("cmd=id"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	a.execRun(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled exec must 403, got %d", w.Code)
	}
	// The nav item must not render when exec is off.
	pw := httptest.NewRecorder()
	a.execPage(pw, httptest.NewRequest("GET", "/shell", nil))
	if strings.Contains(pw.Body.String(), `<a href="/shell"`) {
		t.Error("Shell nav item shown while exec is disabled")
	}
	if !strings.Contains(pw.Body.String(), "shell is off") {
		t.Error("disabled exec page should explain it is off")
	}
}

func TestExecRun(t *testing.T) {
	a := appWithExec(t)
	w := postCmd(t, a, "echo isolation-probe")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "isolation-probe") || !strings.Contains(body, "exit status 0") {
		t.Fatalf("unexpected output: %q", body)
	}
}

func TestExecNonZeroExit(t *testing.T) {
	a := appWithExec(t)
	// A subshell, so the session shell is not terminated by the exit.
	w := postCmd(t, a, "(exit 7)")
	if !strings.Contains(w.Body.String(), "exit status 7") {
		t.Fatalf("exit code not reported: %q", w.Body.String())
	}
}

// TestShellSessionState is the point of the persistent session: state set by one
// command is visible to the next.
func TestShellSessionState(t *testing.T) {
	a := appWithExec(t)
	sess, err := a.shells.session("state-test")
	if err != nil {
		t.Fatal(err)
	}
	var b1 bytes.Buffer
	sess.run(&b1, "export HGVAR=42; cd /tmp")
	var b2 bytes.Buffer
	sess.run(&b2, "echo val=$HGVAR pwd=$(pwd)")
	if !strings.Contains(b2.String(), "val=42") {
		t.Errorf("exported var did not persist: %q", b2.String())
	}
	if !strings.Contains(b2.String(), "pwd=/tmp") {
		t.Errorf("working directory did not persist: %q", b2.String())
	}
}

func TestExecPageRenders(t *testing.T) {
	a := appWithExec(t)
	w := httptest.NewRecorder()
	a.execPage(w, httptest.NewRequest("GET", "/shell", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "In-pod shell") {
		t.Fatalf("page: %d", w.Code)
	}
}
