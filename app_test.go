package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func clearDBEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"DATABASE_HOST", "DB_HOST", "MYSQL_HOST", "DATABASE_PORT", "DB_PORT", "MYSQL_PORT",
		"DATABASE_NAME", "DB_DATABASE", "DB_NAME", "MYSQL_DATABASE",
		"DATABASE_USERNAME", "DB_USERNAME", "DB_USER", "MYSQL_USER",
		"DATABASE_PASSWORD", "DB_PASSWORD", "MYSQL_PASSWORD",
		"DATABASE_URL", "DB_URL", "MYSQL_URL", "DB_TLS_MODE", "DB_CA_FILE",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadSettingsFromVars(t *testing.T) {
	clearDBEnv(t)
	t.Setenv("DATABASE_HOST", "db.internal")
	t.Setenv("DATABASE_NAME", "shop")
	t.Setenv("DATABASE_USERNAME", "app")
	t.Setenv("DATABASE_PASSWORD", "secret")
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	want := dbSettings{Host: "db.internal", Port: "3306", Name: "shop", User: "app", Password: "secret", TLSMode: "required"}
	if s != want {
		t.Fatalf("got %+v, want %+v", s, want)
	}
}

func TestLoadSettingsFromURL(t *testing.T) {
	cases := map[string]string{
		"mysql://u:p%40ss@h:3307/db":                             "required",
		"mysql://u:p%40ss@h:3307/db?ssl-mode=REQUIRED":           "required",
		"mysql://u:p%40ss@h:3307/db?ssl-mode=DISABLED":           "disabled",
		"mysql://u:p%40ss@h:3307/db?ssl-mode=VERIFY_CA":          "verify-ca",
		"mysql://u:p%40ss@h:3307/db?ssl-mode=VERIFY_IDENTITY":    "verify-identity",
		"mysql://u:p%40ss@h:3307/db?ssl-mode=preferred&other=on": "required",
	}
	for raw, mode := range cases {
		clearDBEnv(t)
		t.Setenv("DATABASE_URL", raw)
		s, err := loadSettings()
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		want := dbSettings{Host: "h", Port: "3307", Name: "db", User: "u", Password: "p@ss", TLSMode: mode}
		if s != want {
			t.Errorf("%s: got %+v, want %+v", raw, s, want)
		}
	}
}

func TestLoadSettingsErrors(t *testing.T) {
	clearDBEnv(t)
	if _, err := loadSettings(); err == nil {
		t.Error("expected error with no configuration")
	}
	t.Setenv("DATABASE_URL", "postgres://u:p@h/db")
	if _, err := loadSettings(); err == nil {
		t.Error("expected error for a non-mysql URL")
	}
}

func TestTLSConfig(t *testing.T) {
	if c, err := (dbSettings{TLSMode: "disabled"}).tlsConfig(); c != nil || err != nil {
		t.Errorf("disabled: got %v, %v", c, err)
	}
	if c, err := (dbSettings{TLSMode: "required"}).tlsConfig(); c == nil || err != nil {
		t.Errorf("required: got %v, %v", c, err)
	}
	if _, err := (dbSettings{TLSMode: "verify-ca"}).tlsConfig(); err == nil {
		t.Error("verify-ca without DB_CA_FILE should fail")
	}
	if _, err := (dbSettings{TLSMode: "bogus"}).tlsConfig(); err == nil {
		t.Error("invalid mode should fail")
	}
}

func TestValidate(t *testing.T) {
	in := customerInput{Name: "  Ana Lima ", Email: " ANA@Example.com ", State: "sp", Plan: "", BirthDate: "1990-05-01"}
	errs, birth := in.validate()
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if in.Name != "Ana Lima" || in.Email != "ana@example.com" || in.State != "SP" || in.Plan != "free" {
		t.Errorf("not normalized: %+v", in)
	}
	if birth == nil || birth.Format("2006-01-02") != "1990-05-01" {
		t.Errorf("birth = %v", birth)
	}

	bad := customerInput{Name: "A", Email: "Ana <ana@example.com>", Phone: "abc", State: "XX", Plan: "gold",
		BirthDate: "2999-01-01", City: strings.Repeat("x", 81), Notes: strings.Repeat("x", 2001)}
	errs, _ = bad.validate()
	var got []string
	for k := range errs {
		got = append(got, k)
	}
	for _, f := range []string{"name", "email", "phone", "state", "plan", "birth_date", "city", "notes"} {
		if _, ok := errs[f]; !ok {
			t.Errorf("missing error for %s (got %v)", f, got)
		}
	}
}

func TestListQueryWhere(t *testing.T) {
	where, args := listQuery{}.where()
	if where != "" || args != nil {
		t.Errorf("empty query: %q %v", where, args)
	}
	where, args = listQuery{Search: "50%_off", State: "SP", Plan: "pro"}.where()
	if !strings.Contains(where, "state = ?") || !strings.Contains(where, "plan = ?") {
		t.Errorf("where = %q", where)
	}
	like := `%50\%\_off%`
	want := []any{like, like, like, like, "SP", "pro"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestQueryFrom(t *testing.T) {
	r := httptest.NewRequest("GET", "/customers?q=+silva+&state=sp&plan=PRO&page=-3&per_page=9999", nil)
	got := queryFrom(r)
	want := listQuery{Search: "silva", State: "SP", Plan: "pro", Page: 1, PerPage: 20}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	r = httptest.NewRequest("GET", "/customers?state=ZZ&plan=gold", nil)
	if got := queryFrom(r); got.State != "" || got.Plan != "" {
		t.Errorf("invalid filters kept: %+v", got)
	}
}

func TestCSVSafe(t *testing.T) {
	cases := map[string]string{"": "", "Ana": "Ana", "=SUM(A1)": "'=SUM(A1)", "+55 11": "'+55 11", "@x": "'@x", "-1": "'-1"}
	for in, want := range cases {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProtect(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	a := &app{authUser: "admin", authPass: "pw"}
	h := a.protect(ok)

	do := func(method, path string, hdr map[string]string, auth bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://app.example"+path, nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		if auth {
			r.SetBasicAuth("admin", "pw")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	if w := do("GET", "/readyz", nil, false); w.Code != http.StatusNoContent {
		t.Errorf("probe without auth: %d", w.Code)
	}
	if w := do("GET", "/customers?page=2", nil, false); w.Code != http.StatusSeeOther ||
		w.Header().Get("Location") != "/login?next=%2Fcustomers%3Fpage%3D2" {
		t.Errorf("no auth page: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := do("GET", "/api/customers", nil, false); w.Code != http.StatusUnauthorized {
		t.Errorf("no auth API: %d", w.Code)
	} else if w.Header().Get("WWW-Authenticate") != "" {
		t.Error("API 401 must not trigger the browser basic-auth prompt")
	}
	if w := do("GET", "/login", nil, false); w.Code != http.StatusNoContent {
		t.Errorf("login page must be open: %d", w.Code)
	}
	if w := do("GET", "/customers", nil, true); w.Code != http.StatusNoContent {
		t.Errorf("auth: %d", w.Code)
	} else if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing security headers")
	}
	cases := []struct {
		hdr  map[string]string
		want int
	}{
		{nil, http.StatusNoContent}, // API client
		{map[string]string{"Origin": "http://app.example"}, http.StatusNoContent},
		{map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusNoContent},
		{map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://app.example"}, http.StatusForbidden},
	}
	for _, c := range cases {
		if w := do("POST", "/customers", c.hdr, true); w.Code != c.want {
			t.Errorf("POST with %v: %d, want %d", c.hdr, w.Code, c.want)
		}
	}
}

func TestReadyzWithoutDatabase(t *testing.T) {
	clearDBEnv(t)
	a := &app{pages: loadPages()}
	_, a.dbErr = loadSettings()
	srv := a.routes()

	for path, want := range map[string]int{
		"/healthz":       http.StatusOK,
		"/readyz":        http.StatusServiceUnavailable,
		"/customers":     http.StatusServiceUnavailable,
		"/api/customers": http.StatusServiceUnavailable,
		"/status":        http.StatusServiceUnavailable,
	} {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("GET %s: %d, want %d", path, w.Code, want)
		}
	}
}

func TestLoginFlow(t *testing.T) {
	a := &app{authUser: "admin", authPass: "pw", pages: loadPages()}
	srv := a.routes()

	post := func(form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	if w := post(url.Values{"user": {"admin"}, "password": {"wrong"}, "next": {"/status"}}); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), "Invalid user or password") || len(w.Result().Cookies()) != 0 {
		t.Fatalf("bad password: %d", w.Code)
	}

	w := post(url.Values{"user": {"admin"}, "password": {"pw"}, "next": {"//evil.example"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/customers" {
		t.Fatalf("login: %d %q", w.Code, w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Value == "" {
		t.Fatalf("session cookie: %+v", cookies)
	}

	// With the cookie the app answers (503: no database in tests) and shows sign out.
	r := httptest.NewRequest("GET", "/status", nil)
	r.AddCookie(cookies[0])
	w = httptest.NewRecorder()
	a.dbErr = errSchemaPending
	srv.ServeHTTP(w, r)
	if w.Code == http.StatusSeeOther || !strings.Contains(w.Body.String(), "Sign out") {
		t.Errorf("with session: %d", w.Code)
	}

	// A tampered or expired token is rejected; a new password invalidates it.
	if a.validSession(cookies[0].Value+"x", time.Now()) {
		t.Error("tampered token accepted")
	}
	if a.validSession(cookies[0].Value, time.Now().Add(sessionTTL+time.Minute)) {
		t.Error("expired token accepted")
	}
	b := &app{authUser: "admin", authPass: "other"}
	if b.validSession(cookies[0].Value, time.Now()) {
		t.Error("token survived a password change")
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "/customers",
		"/status?x=1":          "/status?x=1",
		"//evil.example":       "/customers",
		"/\\evil.example":      "/customers",
		"https://evil.example": "/customers",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
