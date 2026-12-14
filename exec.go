package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Deliberate in-pod command execution, to simulate a hostile tenant.
//
// A tenant owns its application image and code, so nothing stops it from
// shipping an endpoint that runs commands inside its own container. This is
// that endpoint, on purpose: it is how we probe what a compromised or curious
// tenant can reach from a pod — the service-account token, the Kubernetes API,
// the database, and other namespaces across the network (the isolation
// TUW-94550 is meant to enforce).
//
// It is NOT a platform feature. Guards, because this is remote code execution:
//   - off unless TENANT_EXEC_ENABLED=true (or APP_EXEC_ENABLED);
//   - refuses to run when APP_PASSWORD is empty, so it is never unauthenticated;
//   - same-origin check on the POST (from protect) blocks cross-site abuse;
//   - 30 s timeout, output capped, process group killed on cancel.

const (
	execTimeout   = 30 * time.Second
	execOutputCap = 256 << 10 // 256 KiB
)

type execConfig struct {
	enabled bool
	reason  string   // why it is off, shown on the page
	argv    []string // shell prefix, e.g. ["/bin/busybox","sh","-c"] or ["/bin/sh","-c"]
	shell   string   // human label of the resolved shell
}

// resolveExec decides, once at startup, whether in-pod exec is on and which
// shell to use. Fail closed: any missing precondition disables it.
func resolveExec(enabledRequested bool, hasPassword bool) execConfig {
	if !enabledRequested {
		return execConfig{reason: "set TENANT_EXEC_ENABLED=true to turn it on"}
	}
	if !hasPassword {
		return execConfig{reason: "refusing to expose a shell without APP_PASSWORD (it would be unauthenticated RCE)"}
	}
	// A real tenant ships its own tools; the image bundles busybox so a
	// distroless pod still has a shell with nc/wget/nslookup. Fall back to a
	// system shell for local runs.
	if _, err := os.Stat("/bin/busybox"); err == nil {
		return execConfig{enabled: true, argv: []string{"/bin/busybox", "sh", "-c"}, shell: "busybox sh"}
	}
	for _, sh := range []string{"/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(sh); err == nil {
			return execConfig{enabled: true, argv: []string{sh, "-c"}, shell: sh}
		}
	}
	return execConfig{reason: "no shell found in the image (no /bin/busybox, /bin/sh or /bin/bash)"}
}

// execView is the exported shape the template reads.
type execView struct {
	Enabled bool
	Reason  string
	Shell   string
	Timeout string
}

func (a *app) execPage(w http.ResponseWriter, r *http.Request) {
	d := execView{Enabled: a.exec.enabled, Reason: a.exec.reason, Shell: a.exec.shell, Timeout: execTimeout.String()}
	a.render(w, r, http.StatusOK, "exec", view{Title: "Shell", Nav: "exec", Data: d})
}

// execRun streams the combined stdout/stderr of one command, as a hostile
// tenant's own agent would.
func (a *app) execRun(w http.ResponseWriter, r *http.Request) {
	if !a.exec.enabled {
		http.Error(w, "in-pod exec is disabled: "+a.exec.reason, http.StatusForbidden)
		return
	}
	cmdline := strings.TrimSpace(r.FormValue("cmd"))
	if cmdline == "" {
		http.Error(w, "empty command", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), execTimeout)
	defer cancel()

	argv := append(append([]string{}, a.exec.argv...), cmdline)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// New process group so a hung child tree is killed on timeout, not just
	// the shell.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second

	pipe, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cmd.Stderr = cmd.Stdout // merge streams in call order

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)

	if err := cmd.Start(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	limited := io.LimitReader(pipe, execOutputCap+1)
	br := bufio.NewReader(limited)
	var written int64
	buf := make([]byte, 4096)
	for {
		n, rerr := br.Read(buf)
		if n > 0 {
			if written+int64(n) > execOutputCap {
				n = int(execOutputCap - written)
			}
			w.Write(buf[:n])
			written += int64(n)
			if flusher != nil {
				flusher.Flush()
			}
			if written >= execOutputCap {
				cancel()
				fmt.Fprintf(w, "\n--- output truncated at %d bytes ---\n", execOutputCap)
				break
			}
		}
		if rerr != nil {
			break
		}
	}
	// Drain anything left so Wait does not block on a full pipe.
	io.Copy(io.Discard, pipe)

	err = cmd.Wait()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		fmt.Fprintf(w, "\n--- killed after %s ---\n", execTimeout)
	case err != nil:
		if ee, ok := err.(*exec.ExitError); ok {
			fmt.Fprintf(w, "\n--- exit status %d ---\n", ee.ExitCode())
		} else {
			fmt.Fprintf(w, "\n--- %v ---\n", err)
		}
	default:
		fmt.Fprint(w, "\n--- exit status 0 ---\n")
	}
	if flusher != nil {
		flusher.Flush()
	}
}
