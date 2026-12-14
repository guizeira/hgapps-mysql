package main

import (
	"context"
	"embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

func fmtDate(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

type pages map[string]*template.Template

var funcs = template.FuncMap{
	"date":     fmtDate,
	"ts":       func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") },
	"add":      func(a, b int) int { return a + b },
	"initials": initials,
	"hue":      hue,
	"day":      func(t time.Time) string { return t.UTC().Format("Jan 2, 2006") },
	"clock":    func(t time.Time) string { return t.UTC().Format("15:04") },
	"title":    func(s string) string { return strings.ToUpper(s[:1]) + s[1:] },
	"uptime":   uptime,
	"secs":     func(n int64) string { return uptime(strconv.FormatInt(n, 10)) },
	"bytes":    bytesHuman,
	"pct": func(a, b int64) int64 {
		if b == 0 {
			return 0
		}
		return a * 100 / b
	},
}

func loadPages() pages {
	p := pages{}
	for _, name := range []string{"list", "form", "status", "login", "kube", "exec"} {
		p[name] = template.Must(template.New("").Funcs(funcs).ParseFS(templateFS,
			"templates/layout.html", "templates/styles.html", "templates/icons.html", "templates/"+name+".html"))
	}
	return p
}

type view struct {
	Title    string
	Nav      string
	Pod      string
	Flash    string
	FlashErr bool // the flash reports a failure (?err=)
	Error    string
	Plans    []string
	States   []string
	Data     any
	Bare     bool // no navigation (login page)
	LoggedIn bool // shows the user and the sign-out button
	User     string
	ExecOn   bool // in-pod exec is enabled (shows the Shell nav item)
}

// initials returns up to two uppercase letters for an avatar ("Ana Lima" -> "AL").
func initials(name string) string {
	f := strings.Fields(name)
	if len(f) == 0 {
		return "?"
	}
	out := []rune{[]rune(f[0])[0]}
	if len(f) > 1 {
		out = append(out, []rune(f[len(f)-1])[0])
	}
	return strings.ToUpper(string(out))
}

// hue gives each name a stable avatar colour (0-359).
func hue(name string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(name))
	return h.Sum32() % 360
}

// uptime turns MySQL's Uptime seconds into "3d 4h 12m".
func uptime(s string) string {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	d, h, m := n/86400, n%86400/3600, n%3600/60
	switch {
	case d > 0:
		return fmt.Sprintf("%dd %dh %dm", d, h, m)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, n%60)
	}
	return fmt.Sprintf("%ds", n)
}

func (a *app) render(w http.ResponseWriter, r *http.Request, code int, page string, v view) {
	v.Pod, v.Plans, v.States = a.hostname, plans, states
	v.LoggedIn, v.User = !v.Bare && a.loggedIn(r), a.authUser
	v.ExecOn = a.exec.enabled
	if v.Flash == "" {
		v.Flash = r.URL.Query().Get("msg")
	}
	if v.Flash == "" {
		v.Flash = r.URL.Query().Get("err")
		v.FlashErr = v.Flash != ""
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := a.pages[page].ExecuteTemplate(w, "layout", v); err != nil {
		log.Printf("render %s: %v", page, err)
	}
}

func redirectMsg(w http.ResponseWriter, r *http.Request, to, msg string) {
	redirectFlash(w, r, to, "msg", msg)
}

// redirectErr is redirectMsg for failures, so the page shows them as errors.
func redirectErr(w http.ResponseWriter, r *http.Request, to, msg string) {
	redirectFlash(w, r, to, "err", msg)
}

func redirectFlash(w http.ResponseWriter, r *http.Request, to, key, msg string) {
	sep := "?"
	if strings.Contains(to, "?") {
		sep = "&"
	}
	http.Redirect(w, r, to+sep+key+"="+url.QueryEscape(msg), http.StatusSeeOther)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

var errSchemaPending = errors.New("database schema is not ready yet (migrations pending, see logs)")

// ready reports whether the database is usable; pages show the error otherwise.
func (a *app) ready() error {
	if a.dbErr != nil {
		return a.dbErr
	}
	if !a.schemaOK.Load() {
		return errSchemaPending
	}
	return nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", a.readyz)

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/customers", http.StatusFound) })
	mux.HandleFunc("GET /customers", a.listPage)
	mux.HandleFunc("GET /customers/new", a.newPage)
	mux.HandleFunc("POST /customers", a.createForm)
	mux.HandleFunc("GET /customers/{id}", a.editPage)
	mux.HandleFunc("POST /customers/{id}", a.updateForm)
	mux.HandleFunc("POST /customers/{id}/delete", a.deleteForm)
	mux.HandleFunc("GET /customers.csv", a.exportCSV)
	mux.HandleFunc("POST /seed", a.seedForm)
	mux.HandleFunc("POST /seed/delete", a.unseedForm)
	mux.HandleFunc("GET /status", a.statusPage)
	mux.HandleFunc("GET /kubernetes", a.kubePage)
	mux.HandleFunc("GET /shell", a.execPage)
	mux.HandleFunc("POST /shell", a.execRun)
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.loginForm)
	mux.HandleFunc("POST /logout", a.logout)

	mux.HandleFunc("GET /api/db", a.apiDB)
	mux.HandleFunc("GET /api/pod", a.apiKube)
	mux.HandleFunc("GET /api/customers", a.apiList)
	mux.HandleFunc("POST /api/customers", a.apiCreate)
	mux.HandleFunc("GET /api/customers/{id}", a.apiGet)
	mux.HandleFunc("PUT /api/customers/{id}", a.apiUpdate)
	mux.HandleFunc("DELETE /api/customers/{id}", a.apiDelete)

	return logRequests(a.protect(mux))
}

func isProbe(r *http.Request) bool { return r.URL.Path == "/healthz" || r.URL.Path == "/readyz" }

// protect applies security headers, optional authentication and a same-origin
// check on writes.
func (a *app) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		if isProbe(r) {
			next.ServeHTTP(w, r)
			return
		}
		if !isLoginPath(r) && !a.authenticated(r) {
			unauthorized(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && crossOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// crossOrigin uses Sec-Fetch-Site when the browser sends it, else Origin.
// Requests with neither (curl, API clients) are allowed.
func crossOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "same-site", "cross-site":
		return true
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		return err != nil || u.Host != r.Host
	}
	return false
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush keeps streaming (CSV export) working through the wrapper.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isProbe(r) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, rec.code, time.Since(start).Round(time.Millisecond))
	})
}

func (a *app) readyz(w http.ResponseWriter, r *http.Request) {
	if err := a.ready(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "error", "error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := a.db.PingContext(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "error", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func queryFrom(r *http.Request) listQuery {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per <= 0 || per > 200 {
		per = 20
	}
	lq := listQuery{Search: strings.TrimSpace(q.Get("q")), Page: page, PerPage: per}
	if s := strings.ToUpper(q.Get("state")); contains(states, s) {
		lq.State = s
	}
	if p := strings.ToLower(q.Get("plan")); contains(plans, p) {
		lq.Plan = p
	}
	if lq.Page < 1 {
		lq.Page = 1
	}
	return lq
}

func (lq listQuery) values(page int) string {
	v := url.Values{}
	if lq.Search != "" {
		v.Set("q", lq.Search)
	}
	if lq.State != "" {
		v.Set("state", lq.State)
	}
	if lq.Plan != "" {
		v.Set("plan", lq.Plan)
	}
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	return v.Encode()
}

// ---------- HTML pages ----------

type listData struct {
	Query    listQuery
	Result   listResult
	Stats    stats
	PrevURL  string
	NextURL  string
	CSVURL   string
	From, To int64 // 1-based range of the rows on this page
	Elapsed  time.Duration
	Filtered bool
}

func (a *app) listPage(w http.ResponseWriter, r *http.Request) {
	v := view{Title: "Customers", Nav: "customers"}
	if err := a.ready(); err != nil {
		v.Error = err.Error()
		a.render(w, r, http.StatusServiceUnavailable, "list", v)
		return
	}
	lq := queryFrom(r)
	d := listData{Query: lq, Filtered: lq.Search != "" || lq.State != "" || lq.Plan != ""}
	start := time.Now()
	res, err := a.store.list(r.Context(), lq)
	d.Elapsed = time.Since(start).Round(time.Millisecond)
	if err != nil {
		v.Error = err.Error()
		a.render(w, r, http.StatusServiceUnavailable, "list", v)
		return
	}
	d.Result = res
	if n := len(res.Items); n > 0 {
		d.From = int64((lq.Page-1)*lq.PerPage) + 1
		d.To = d.From + int64(n) - 1
	}
	if st, err := a.store.stats(r.Context()); err == nil {
		d.Stats = st
	}
	if lq.Page > 1 {
		d.PrevURL = "/customers?" + lq.values(lq.Page-1)
	}
	if lq.Page < res.Pages {
		d.NextURL = "/customers?" + lq.values(lq.Page+1)
	}
	d.CSVURL = "/customers.csv?" + lq.values(1)
	v.Data = d
	a.render(w, r, http.StatusOK, "list", v)
}

type formData struct {
	ID       int64
	Input    customerInput
	Errors   map[string]string
	Customer *customer
}

func (a *app) newPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "form", view{Title: "New customer", Nav: "new",
		Data: formData{Input: customerInput{Plan: "free", Active: true}, Errors: map[string]string{}}})
}

func inputFromForm(r *http.Request) customerInput {
	return customerInput{
		Name: r.FormValue("name"), Email: r.FormValue("email"), Phone: r.FormValue("phone"),
		BirthDate: r.FormValue("birth_date"), City: r.FormValue("city"), State: r.FormValue("state"),
		Plan: r.FormValue("plan"), Active: r.FormValue("active") == "on", Notes: r.FormValue("notes"),
	}
}

func (a *app) createForm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	in := inputFromForm(r)
	v := view{Title: "New customer", Nav: "new"}
	if err := a.ready(); err != nil {
		v.Error = err.Error()
		v.Data = formData{Input: in, Errors: map[string]string{}}
		a.render(w, r, http.StatusServiceUnavailable, "form", v)
		return
	}
	errs, birth := in.validate()
	if len(errs) == 0 {
		id, err := a.store.create(r.Context(), in, birth)
		switch {
		case isDuplicate(err):
			errs["email"] = "This e-mail is already registered."
		case err != nil:
			v.Error = err.Error()
		default:
			redirectMsg(w, r, fmt.Sprintf("/customers/%d", id), "Customer created.")
			return
		}
	}
	v.Data = formData{Input: in, Errors: errs}
	a.render(w, r, http.StatusUnprocessableEntity, "form", v)
}

func (a *app) editPage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	v := view{Title: "Edit customer", Nav: "customers"}
	if err := a.ready(); err != nil {
		v.Error = err.Error()
		a.render(w, r, http.StatusServiceUnavailable, "form", v)
		return
	}
	c, err := a.store.get(r.Context(), id)
	if errors.Is(err, errNotFound) {
		redirectErr(w, r, "/customers", fmt.Sprintf("Customer %d not found.", id))
		return
	}
	if err != nil {
		v.Error = err.Error()
		a.render(w, r, http.StatusServiceUnavailable, "form", v)
		return
	}
	v.Title = c.Name
	v.Data = formData{ID: id, Input: inputFrom(c), Errors: map[string]string{}, Customer: &c}
	a.render(w, r, http.StatusOK, "form", v)
}

func (a *app) updateForm(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	in := inputFromForm(r)
	v := view{Title: "Edit customer", Nav: "customers"}
	if err := a.ready(); err != nil {
		v.Error = err.Error()
		a.render(w, r, http.StatusServiceUnavailable, "form", v)
		return
	}
	errs, birth := in.validate()
	if len(errs) == 0 {
		err := a.store.update(r.Context(), id, in, birth)
		switch {
		case errors.Is(err, errNotFound):
			redirectErr(w, r, "/customers", fmt.Sprintf("Customer %d not found.", id))
			return
		case isDuplicate(err):
			errs["email"] = "This e-mail is already registered."
		case err != nil:
			v.Error = err.Error()
		default:
			redirectMsg(w, r, fmt.Sprintf("/customers/%d", id), "Changes saved.")
			return
		}
	}
	fd := formData{ID: id, Input: in, Errors: errs}
	if c, err := a.store.get(r.Context(), id); err == nil {
		fd.Customer = &c
	}
	v.Data = fd
	a.render(w, r, http.StatusUnprocessableEntity, "form", v)
}

func (a *app) deleteForm(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := a.ready(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	switch err := a.store.delete(r.Context(), id); {
	case errors.Is(err, errNotFound):
		redirectErr(w, r, "/customers", fmt.Sprintf("Customer %d not found.", id))
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		redirectMsg(w, r, "/customers", fmt.Sprintf("Customer %d deleted.", id))
	}
}

func (a *app) exportCSV(w http.ResponseWriter, r *http.Request) {
	if err := a.ready(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="customers-%s.csv"`, time.Now().UTC().Format("20060102-150405")))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"id", "name", "email", "phone", "birth_date", "city", "state", "plan", "active", "notes", "created_by_pod", "created_at", "updated_at"})
	err := a.store.each(r.Context(), queryFrom(r), func(c customer) error {
		return cw.Write([]string{strconv.FormatInt(c.ID, 10), csvSafe(c.Name), csvSafe(c.Email), csvSafe(c.Phone), fmtDate(c.BirthDate),
			csvSafe(c.City), c.State, c.Plan, strconv.FormatBool(c.Active), csvSafe(c.Notes), c.CreatedByPod,
			c.CreatedAt.UTC().Format(time.RFC3339), c.UpdatedAt.UTC().Format(time.RFC3339)})
	})
	cw.Flush()
	if err != nil {
		log.Printf("csv export: %v", err)
	}
}

// csvSafe stops spreadsheet formula injection in exported cells.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func (a *app) seedForm(w http.ResponseWriter, r *http.Request) {
	if err := a.ready(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	n, _ := strconv.Atoi(r.FormValue("count"))
	if n < 1 || n > 5000 {
		n = 100
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	d, err := a.store.seed(ctx, n)
	if err != nil {
		redirectErr(w, r, "/customers", "Seed failed: "+err.Error())
		return
	}
	redirectMsg(w, r, "/customers", fmt.Sprintf("%d fake customers inserted in one transaction in %s.", n, d.Round(time.Millisecond)))
}

func (a *app) unseedForm(w http.ResponseWriter, r *http.Request) {
	if err := a.ready(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	n, err := a.store.deleteSeeded(r.Context())
	if err != nil {
		redirectErr(w, r, "/customers", "Cleanup failed: "+err.Error())
		return
	}
	redirectMsg(w, r, "/customers", fmt.Sprintf("%d fake customers deleted.", n))
}

// ---------- status ----------

type dbInfo struct {
	Host           string `json:"host"`
	Port           string `json:"port"`
	Database       string `json:"database"`
	User           string `json:"user"`
	TLSMode        string `json:"tls_mode"`
	Version        string `json:"version,omitempty"`
	ServerHostname string `json:"server_hostname,omitempty"`
	CurrentUser    string `json:"current_user,omitempty"`
	SSLVersion     string `json:"ssl_version,omitempty"`
	SSLCipher      string `json:"ssl_cipher,omitempty"`
	SecureRequired string `json:"require_secure_transport,omitempty"`
	ServerTime     string `json:"server_time,omitempty"`
	Uptime         string `json:"server_uptime_seconds,omitempty"`
	MaxConnections string `json:"max_connections,omitempty"`
	Threads        string `json:"threads_connected,omitempty"`
	TableRows      int64  `json:"customers_rows"`
	TableSizeKB    int64  `json:"customers_size_kb"`
	Migration      int    `json:"schema_version"`
	PoolOpen       int    `json:"pool_open_connections"`
	PoolInUse      int    `json:"pool_in_use"`
	LatencyMS      int64  `json:"ping_latency_ms"`
	Error          string `json:"error,omitempty"`
}

func (a *app) info(ctx context.Context) dbInfo {
	i := dbInfo{Host: a.settings.Host, Port: a.settings.Port, Database: a.settings.Name, User: a.settings.User, TLSMode: a.settings.TLSMode}
	// Only the connection is needed here, so the page works while migrations are pending.
	if a.dbErr != nil {
		i.Error = a.dbErr.Error()
		return i
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	// One connection so the session status matches this session.
	conn, err := a.db.Conn(ctx)
	if err != nil {
		i.Error = err.Error()
		return i
	}
	defer conn.Close()
	if err := conn.PingContext(ctx); err != nil {
		i.Error = err.Error()
		return i
	}
	i.LatencyMS = time.Since(start).Milliseconds()
	if err := conn.QueryRowContext(ctx, "SELECT VERSION(), @@hostname, CURRENT_USER(), @@require_secure_transport, @@max_connections, DATE_FORMAT(UTC_TIMESTAMP(), '%Y-%m-%d %H:%i:%s')").
		Scan(&i.Version, &i.ServerHostname, &i.CurrentUser, &i.SecureRequired, &i.MaxConnections, &i.ServerTime); err != nil {
		i.Error = err.Error()
		return i
	}
	var name string
	_ = conn.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_version'").Scan(&name, &i.SSLVersion)
	_ = conn.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&name, &i.SSLCipher)
	_ = conn.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Uptime'").Scan(&name, &i.Uptime)
	_ = conn.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Threads_connected'").Scan(&name, &i.Threads)
	_ = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM customers").Scan(&i.TableRows)
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE((data_length + index_length) DIV 1024, 0) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'customers'`).Scan(&i.TableSizeKB)
	_ = conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&i.Migration)
	s := a.db.Stats()
	i.PoolOpen, i.PoolInUse = s.OpenConnections, s.InUse
	return i
}

func (a *app) statusPage(w http.ResponseWriter, r *http.Request) {
	i := a.info(r.Context())
	code := http.StatusOK
	if i.Error != "" {
		code = http.StatusServiceUnavailable
	}
	a.render(w, r, code, "status", view{Title: "Database status", Nav: "status", Data: i})
}

// ---------- JSON API ----------

func (a *app) apiDB(w http.ResponseWriter, r *http.Request) {
	i := a.info(r.Context())
	code := http.StatusOK
	if i.Error != "" {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, i)
}

func apiError(w http.ResponseWriter, code int, msg string, fields map[string]string) {
	body := map[string]any{"error": msg}
	if len(fields) > 0 {
		body["fields"] = fields
	}
	writeJSON(w, code, body)
}

func (a *app) apiList(w http.ResponseWriter, r *http.Request) {
	if err := a.ready(); err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	lq := queryFrom(r)
	res, err := a.store.list(r.Context(), lq)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": res.Items, "total": res.Total, "page": lq.Page, "pages": res.Pages})
}

func decodeInput(w http.ResponseWriter, r *http.Request) (customerInput, error) {
	in := customerInput{Active: true}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	err := dec.Decode(&in)
	return in, err
}

func (a *app) apiCreate(w http.ResponseWriter, r *http.Request) {
	if err := a.ready(); err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	in, err := decodeInput(w, r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "invalid JSON: "+err.Error(), nil)
		return
	}
	errs, birth := in.validate()
	if len(errs) > 0 {
		apiError(w, http.StatusUnprocessableEntity, "validation failed", errs)
		return
	}
	id, err := a.store.create(r.Context(), in, birth)
	if isDuplicate(err) {
		apiError(w, http.StatusConflict, "e-mail already registered", map[string]string{"email": "duplicate"})
		return
	}
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	a.writeCustomer(w, r, http.StatusCreated, id)
}

// writeCustomer answers with the stored row, so the client sees server-set fields.
func (a *app) writeCustomer(w http.ResponseWriter, r *http.Request, code int, id int64) {
	c, err := a.store.get(r.Context(), id)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	writeJSON(w, code, c)
}

func (a *app) apiGet(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not found", nil)
		return
	}
	if err := a.ready(); err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	c, err := a.store.get(r.Context(), id)
	if errors.Is(err, errNotFound) {
		apiError(w, http.StatusNotFound, err.Error(), nil)
		return
	}
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (a *app) apiUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not found", nil)
		return
	}
	if err := a.ready(); err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	in, err := decodeInput(w, r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "invalid JSON: "+err.Error(), nil)
		return
	}
	errs, birth := in.validate()
	if len(errs) > 0 {
		apiError(w, http.StatusUnprocessableEntity, "validation failed", errs)
		return
	}
	err = a.store.update(r.Context(), id, in, birth)
	switch {
	case errors.Is(err, errNotFound):
		apiError(w, http.StatusNotFound, err.Error(), nil)
	case isDuplicate(err):
		apiError(w, http.StatusConflict, "e-mail already registered", map[string]string{"email": "duplicate"})
	case err != nil:
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
	default:
		a.writeCustomer(w, r, http.StatusOK, id)
	}
}

func (a *app) apiDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not found", nil)
		return
	}
	if err := a.ready(); err != nil {
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
		return
	}
	switch err := a.store.delete(r.Context(), id); {
	case errors.Is(err, errNotFound):
		apiError(w, http.StatusNotFound, err.Error(), nil)
	case err != nil:
		apiError(w, http.StatusServiceUnavailable, err.Error(), nil)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
