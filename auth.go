package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookie = "hgapps_session"
	sessionTTL    = 12 * time.Hour
	loginDelay    = time.Second // slows down password guessing
)

// The session is a stateless signed cookie ("<expiry>.<mac>"), so every
// replica accepts it without shared storage. The key is derived from
// APP_PASSWORD: changing the password logs everyone out.
func (a *app) sessionKey() []byte {
	m := hmac.New(sha256.New, []byte(a.authPass))
	m.Write([]byte("hgapps-mysql session v1"))
	return m.Sum(nil)
}

func (a *app) sessionMAC(exp string) string {
	m := hmac.New(sha256.New, a.sessionKey())
	m.Write([]byte(a.authUser + "|" + exp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *app) newSession(now time.Time) string {
	exp := strconv.FormatInt(now.Add(sessionTTL).Unix(), 10)
	return exp + "." + a.sessionMAC(exp)
}

func (a *app) validSession(token string, now time.Time) bool {
	exp, mac, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || now.Unix() >= n {
		return false
	}
	return hmac.Equal([]byte(mac), []byte(a.sessionMAC(exp)))
}

func (a *app) checkCredentials(user, pass string) bool {
	u := subtle.ConstantTimeCompare([]byte(user), []byte(a.authUser))
	p := subtle.ConstantTimeCompare([]byte(pass), []byte(a.authPass))
	return u&p == 1
}

// authenticated accepts the session cookie (browser) or basic auth (API clients).
func (a *app) authenticated(r *http.Request) bool {
	if a.authPass == "" {
		return true
	}
	if c, err := r.Cookie(sessionCookie); err == nil && a.validSession(c.Value, time.Now()) {
		return true
	}
	if u, p, ok := r.BasicAuth(); ok && a.checkCredentials(u, p) {
		return true
	}
	return false
}

// loggedIn is true when a browser session exists (shows the sign-out button).
func (a *app) loggedIn(r *http.Request) bool {
	if a.authPass == "" {
		return false
	}
	c, err := r.Cookie(sessionCookie)
	return err == nil && a.validSession(c.Value, time.Now())
}

func isLoginPath(r *http.Request) bool { return r.URL.Path == "/login" }

// unauthorized answers 401 JSON on the API and sends browsers to the login page.
func unauthorized(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required (basic auth)"})
		return
	}
	next := "/"
	if r.Method == http.MethodGet {
		next = r.URL.RequestURI()
	}
	http.Redirect(w, r, "/login?next="+url.QueryEscape(next), http.StatusSeeOther)
}

// safeNext only allows local paths, so the login cannot redirect elsewhere.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/customers"
	}
	return next
}

func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *app) setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

type loginData struct {
	User  string
	Next  string
	Error string
}

func (a *app) loginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if a.authPass == "" || a.loggedIn(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	a.render(w, r, http.StatusOK, "login", view{Title: "Sign in", Bare: true, Data: loginData{Next: next}})
}

func (a *app) loginForm(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.FormValue("next"))
	if a.authPass == "" {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	user := strings.TrimSpace(r.FormValue("user"))
	if !a.checkCredentials(user, r.FormValue("password")) {
		time.Sleep(loginDelay)
		a.render(w, r, http.StatusUnauthorized, "login", view{Title: "Sign in", Bare: true,
			Data: loginData{User: user, Next: next, Error: "Invalid user or password."}})
		return
	}
	a.setSessionCookie(w, r, a.newSession(time.Now()), int(sessionTTL.Seconds()))
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	a.setSessionCookie(w, r, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
