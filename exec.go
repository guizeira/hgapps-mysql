package main

import (
	"net/http"
	"os"
	"strings"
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
// Commands run in a persistent per-browser shell session (see shell.go), so
// cd, export and variables carry across commands.
//
// It is NOT a platform feature. Guards, because this is remote code execution:
//   - off unless TENANT_EXEC_ENABLED=true (or APP_EXEC_ENABLED);
//   - refuses to run when APP_PASSWORD is empty, so it is never unauthenticated;
//   - same-origin check on the POST (from protect) blocks cross-site abuse;
//   - per-command timeout, output capped, process group killed on cancel.

type execConfig struct {
	enabled   bool
	reason    string   // why it is off, shown on the page
	shell     string   // human label of the resolved shell
	shellArgv []string // shell that reads commands on stdin (no -c), e.g. ["/bin/bash"] or ["/bin/busybox","sh"]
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
	// A real tenant ships its own tools; busybox gives a distroless pod a shell
	// with nc/wget/nslookup. Fall back to a system shell otherwise.
	if _, err := os.Stat("/bin/busybox"); err == nil {
		return execConfig{enabled: true, shellArgv: []string{"/bin/busybox", "sh"}, shell: "busybox sh"}
	}
	for _, sh := range []string{"/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(sh); err == nil {
			return execConfig{enabled: true, shellArgv: []string{sh}, shell: sh}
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
	d := execView{Enabled: a.exec.enabled, Reason: a.exec.reason, Shell: a.exec.shell, Timeout: shellCmdTimeout.String()}
	a.render(w, r, http.StatusOK, "exec", view{Title: "Shell", Nav: "exec", Data: d})
}

// execRun runs one command in this browser's persistent shell session and
// streams the combined stdout/stderr back.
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
	sess, err := a.shells.session(shellID(w, r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	sess.run(w, cmdline)
}
