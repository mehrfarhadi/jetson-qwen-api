package main

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

//go:embed web/*
var portalFiles embed.FS

var portalTemplate = template.Must(template.ParseFS(portalFiles, "web/portal.html"))
var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{2,31}$`)

func validUsername(name string) bool { return usernamePattern.MatchString(name) }

const sessionCookie = "__Host-jetson_session"
const sessionLifetime = 12 * time.Hour

type page struct {
	View, Error, Secret, SecretLabel, Invite, APIURL string
	User                                             account
	Accounts                                         []account
	Keys                                             []apiKey
	Events                                           []auditEvent
}

type portal struct {
	db           *store
	origin       string
	fakePassword []byte

	loginMu     sync.Mutex
	loginMinute int64
	loginCount  int
	loginSlots  chan struct{}
}

func serviceRoutes(db *store, upstream http.Handler, publicURL string) http.Handler {
	fakePassword, err := passwordHash("unused-account-placeholder")
	if err != nil {
		panic(err)
	}
	p := &portal{db: db, origin: strings.TrimRight(publicURL, "/"), fakePassword: fakePassword, loginSlots: make(chan struct{}, 2)}
	browser := http.NewServeMux()
	browser.HandleFunc("GET /{$}", p.home)
	browser.HandleFunc("GET /login", func(w http.ResponseWriter, _ *http.Request) {
		p.render(w, 200, page{View: "login"})
	})
	browser.HandleFunc("POST /login", p.login)
	browser.HandleFunc("GET /invite", func(w http.ResponseWriter, r *http.Request) {
		p.render(w, 200, page{View: "invite", Invite: r.URL.Query().Get("token")})
	})
	browser.HandleFunc("POST /invite", p.acceptInvite)
	browser.HandleFunc("POST /logout", p.logout)
	browser.HandleFunc("GET /admin", p.adminHome)
	browser.HandleFunc("POST /admin", p.adminAction)
	browser.HandleFunc("GET /assets/style.css", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		css, _ := portalFiles.ReadFile("web/style.css")
		_, _ = w.Write(css)
	})
	handled := http.NewCrossOriginProtection().Handler(browser)

	mux := http.NewServeMux()
	mux.Handle("/v1/", inferenceAPI(db, upstream))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "Account store unavailable", 503)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", handled)
	return mux
}

func (p *portal) render(w http.ResponseWriter, status int, data page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	data.APIURL = p.origin + "/v1"
	w.WriteHeader(status)
	if err := portalTemplate.ExecuteTemplate(w, "portal.html", data); err != nil {
		log.Printf("render portal: %v", err)
	}
}

func parseForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", 400)
		return false
	}
	return true
}

func setSession(w http.ResponseWriter, secret string, age int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: secret, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: age,
	})
}

func (p *portal) require(w http.ResponseWriter, r *http.Request, admin bool) (account, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err == nil {
		user, err := p.db.authenticated(r.Context(), "sessions", cookie.Value)
		switch {
		case err == nil && (!admin || user.Role == "admin"):
			return user, true
		case err == nil:
			http.Error(w, "Administrator access required", 403)
			return account{}, false
		case !errors.Is(err, sql.ErrNoRows):
			http.Error(w, "Account store unavailable", 503)
			return account{}, false
		}
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
	return account{}, false
}

func (p *portal) home(w http.ResponseWriter, r *http.Request) {
	user, ok := p.require(w, r, false)
	if !ok {
		return
	}
	if user.Role == "admin" {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	keys, err := p.db.keys(user.ID)
	if err != nil {
		p.internal(w, err)
		return
	}
	p.render(w, 200, page{View: "user", User: user, Keys: keys})
}

func (p *portal) admitLogin() bool {
	p.loginMu.Lock()
	defer p.loginMu.Unlock()
	minute := time.Now().Unix() / 60
	if p.loginMinute != minute {
		p.loginMinute, p.loginCount = minute, 0
	}
	if p.loginCount >= 30 {
		return false
	}
	select {
	case p.loginSlots <- struct{}{}:
		p.loginCount++
		return true
	default:
		return false
	}
}

func (p *portal) login(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !p.admitLogin() {
		w.Header().Set("Retry-After", "30")
		p.render(w, 429, page{View: "login", Error: "Too many sign-in attempts. Try again shortly."})
		return
	}
	defer func() { <-p.loginSlots }()
	name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("username")))
	var id int64
	var hash []byte
	err := p.db.QueryRow("SELECT id,password FROM users WHERE name=? AND active=1 AND password IS NOT NULL", name).Scan(&id, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		p.internal(w, err)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		hash = p.fakePassword
	}
	password := r.PostForm.Get("password")
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || id == 0 || len(password) > 72 {
		p.render(w, 401, page{View: "login", Error: "Username or password is incorrect."})
		return
	}
	raw, session, err := token("")
	if err != nil {
		p.internal(w, err)
		return
	}
	now := time.Now()
	if _, err := p.db.Exec("DELETE FROM sessions WHERE expires<=?", now.Unix()); err != nil {
		p.internal(w, err)
		return
	}
	result, err := p.db.Exec(`INSERT INTO sessions(digest,user_id,epoch,expires)
 SELECT ?,id,session_epoch,? FROM users WHERE id=? AND password=? AND active=1`,
		session, now.Add(sessionLifetime).Unix(), id, hash)
	if err != nil {
		p.internal(w, err)
		return
	}
	affected, err := result.RowsAffected()
	if err != nil {
		p.internal(w, err)
		return
	}
	if affected != 1 {
		p.render(w, 401, page{View: "login", Error: "Account changed. Sign in again."})
		return
	}
	setSession(w, raw, int(sessionLifetime.Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (p *portal) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if _, err := p.db.Exec("DELETE FROM sessions WHERE digest=?", digest(cookie.Value)); err != nil {
			p.internal(w, err)
			return
		}
	}
	setSession(w, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (p *portal) acceptInvite(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	invite := r.PostForm.Get("token")
	view := page{View: "invite", Invite: invite}
	if len(invite) != 64 {
		view.Error = "The setup link is invalid or expired."
		p.render(w, 400, view)
		return
	}
	var id int64
	err := p.db.QueryRow("SELECT id FROM users WHERE invite=? AND invite_until>? AND active=1", digest(invite), time.Now().Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		view.Error = "The setup link is invalid or expired."
		p.render(w, 400, view)
		return
	}
	if err != nil {
		p.internal(w, err)
		return
	}

	password := r.PostForm.Get("password")
	if len(password) < 12 || len(password) > 72 {
		view.Error = "Use a password of 12–72 bytes."
		p.render(w, 400, view)
		return
	}
	if !p.admitLogin() {
		w.Header().Set("Retry-After", "30")
		view.Error = "Too many attempts. Try again shortly."
		p.render(w, 429, view)
		return
	}
	defer func() { <-p.loginSlots }()
	hash, err := passwordHash(password)
	if err != nil {
		p.internal(w, err)
		return
	}
	result, err := p.db.Exec(`UPDATE users SET password=?,invite=NULL,invite_until=NULL WHERE id=? AND invite=? AND invite_until>? AND active=1`,
		hash, id, digest(invite), time.Now().Unix())
	if err != nil {
		p.internal(w, err)
		return
	}
	affected, err := result.RowsAffected()
	if err != nil {
		p.internal(w, err)
		return
	}
	if affected != 1 {
		view.Error = "The setup link is invalid or expired."
		p.render(w, 400, view)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (p *portal) internal(w http.ResponseWriter, err error) {
	log.Printf("portal operation failed: %v", err)
	http.Error(w, "Account service unavailable", 503)
}

func (p *portal) adminHome(w http.ResponseWriter, r *http.Request) {
	user, ok := p.require(w, r, true)
	if ok {
		p.adminPage(w, 200, page{View: "admin", User: user})
	}
}

func (p *portal) adminPage(w http.ResponseWriter, status int, data page) {
	var err error
	data.Accounts, err = p.db.accounts()
	if err != nil {
		p.internal(w, err)
		return
	}
	data.Keys, err = p.db.keys(0)
	if err != nil {
		p.internal(w, err)
		return
	}
	data.Events, err = p.db.recentEvents()
	if err != nil {
		p.internal(w, err)
		return
	}
	p.render(w, status, data)
}

func (p *portal) adminAction(w http.ResponseWriter, r *http.Request) {
	admin, ok := p.require(w, r, true)
	if !ok || !parseForm(w, r) {
		return
	}

	pageData := page{View: "admin", User: admin}
	id, _ := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
	rpm, _ := strconv.Atoi(r.PostForm.Get("rpm"))
	validRPM := rpm >= 1 && rpm <= 10000
	var err error
	switch r.PostForm.Get("action") {
	case "create":
		name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("username")))
		if !validUsername(name) || !validRPM {
			pageData.Error = "Use a 3–32 character username and a limit between 1 and 10,000."
			break
		}
		var raw string
		raw, err = p.db.inviteUser(admin.Name, name, rpm)
		if err == nil {
			pageData.SecretLabel = "One-time setup link for " + name
			pageData.Secret = p.origin + "/invite?token=" + url.QueryEscape(raw)
			pageData.Invite = pageData.Secret
		}
	case "reset":
		var raw string
		var hash []byte
		raw, hash, err = token("")
		if err != nil {
			break
		}
		err = p.db.change(admin.Name, fmt.Sprintf("Reset setup link for user #%d", id),
			"UPDATE users SET password=NULL, invite=?, invite_until=?, session_epoch=session_epoch+1 WHERE id=? AND role='user' AND active=1",
			hash, time.Now().Add(48*time.Hour).Unix(), id)
		if err == nil {
			pageData.SecretLabel = "Replacement one-time setup link"
			pageData.Secret = p.origin + "/invite?token=" + url.QueryEscape(raw)
			pageData.Invite = pageData.Secret
		}
	case "issue":
		label := strings.TrimSpace(r.PostForm.Get("label"))
		if id <= 0 || len(label) < 1 || len(label) > 64 {
			pageData.Error = "Choose an account and enter a key label of 1–64 bytes."
			break
		}
		pageData.Secret, err = p.db.issueKey(admin.Name, id, label)
		pageData.SecretLabel = "New API key"
	case "revoke":
		err = p.db.change(admin.Name, fmt.Sprintf("Revoked key #%d", id), "UPDATE keys SET revoked=1 WHERE id=? AND revoked=0", id)
	case "disable", "enable":
		active := r.PostForm.Get("action") == "enable"
		action := "Disabled"
		if active {
			action = "Enabled"
		}
		err = p.db.change(admin.Name, fmt.Sprintf("%s user #%d", action, id),
			"UPDATE users SET active=?, session_epoch=session_epoch+1 WHERE id=? AND role='user' AND active<>?", active, id, active)
	case "limit":
		if !validRPM {
			pageData.Error = "Enter a limit between 1 and 10,000 requests per minute."
			break
		}
		err = p.db.change(admin.Name, fmt.Sprintf("Changed user #%d limit to %d RPM", id, rpm),
			"UPDATE users SET rpm=? WHERE id=?", rpm, id)
	default:
		pageData.Error = "Invalid action."
	}
	if err != nil {
		log.Printf("administrator action: %v", err)
		pageData.Secret, pageData.Invite = "", ""
		pageData.Error = "The change could not be saved. Check that the username is unique and the selected record is active."
		p.adminPage(w, 409, pageData)
		return
	}
	if pageData.Error != "" {
		p.adminPage(w, 400, pageData)
		return
	}
	if pageData.Secret != "" {
		p.adminPage(w, 200, pageData)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}
