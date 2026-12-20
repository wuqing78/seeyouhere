package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type config struct {
	Addr          string
	DBPath        string
	BaseURL       string
	GoogleID      string
	GoogleSecret  string
	GitHubID      string
	GitHubSecret  string
	SessionSecret string
	AdminSub      string
}

func (c config) oauthConfigured() bool { return c.GoogleID != "" && c.GoogleSecret != "" }
func (c config) cookieSecure() bool    { return strings.HasPrefix(c.BaseURL, "https://") }
func (c config) redirectURI() string {
	return strings.TrimSuffix(c.BaseURL, "/") + "/auth/google/callback"
}
func (c config) githubRedirectURI() string {
	return strings.TrimSuffix(c.BaseURL, "/") + "/auth/github/callback"
}

// ---------------------------------------------------------------------------
// Sessions: stateless signed cookie (HMAC-SHA256 over "sub|expiry"), 30 days.
// ---------------------------------------------------------------------------

const sessionCookieName = "syh_session"
const sessionLifetime = 30 * 24 * time.Hour

func (a *app) signSession(sub string) string {
	payload := sub + "|" + strconv.FormatInt(time.Now().Add(sessionLifetime).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *app) setSessionCookie(w http.ResponseWriter, sub string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    a.signSession(sub),
		Path:     "/",
		MaxAge:   int(sessionLifetime.Seconds()),
		HttpOnly: true,
		Secure:   a.cfg.cookieSecure(),
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *app) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: a.cfg.cookieSecure(), SameSite: http.SameSiteLaxMode,
	})
}

// sessionSub verifies the signed cookie and returns the Google sub, or "".
func (a *app) sessionSub(r *http.Request) string {
	ck, err := r.Cookie(sessionCookieName)
	if err != nil || ck.Value == "" {
		return ""
	}
	parts := strings.Split(ck.Value, ".")
	if len(parts) != 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ""
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return ""
	}
	kv := strings.Split(string(payload), "|")
	if len(kv) != 2 {
		return ""
	}
	exp, err := strconv.ParseInt(kv[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return ""
	}
	return kv[0]
}

// currentUser resolves the session cookie to a user row (nil when logged out).
func (a *app) currentUser(r *http.Request) *user {
	sub := a.sessionSub(r)
	if sub == "" {
		return nil
	}
	u, err := getUserBySub(a.db, sub)
	if err != nil {
		return nil
	}
	return u
}

// signValue produces a tamper-proof token for the name-confirmation step.
func (a *app) signValue(v string) string {
	mac := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	mac.Write([]byte("sign:" + v))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *app) verifyValue(v, sig string) bool {
	return hmac.Equal([]byte(a.signValue(v)), []byte(sig))
}

// ---------------------------------------------------------------------------
// Tiny in-memory per-IP rate limiter (auth + name setup).
// ---------------------------------------------------------------------------

type rateLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newRateLimiter() *rateLimiter { return &rateLimiter{hits: map[string][]time.Time{}} }

func (rl *rateLimiter) allow(ip string, limit int, window time.Duration) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	cut := now.Add(-window)
	kept := rl.hits[ip][:0]
	for _, t := range rl.hits[ip] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		rl.hits[ip] = kept
		return false
	}
	rl.hits[ip] = append(kept, now)
	return true
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip := strings.TrimSpace(strings.Split(xff, ",")[0]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------------------------------------------------------------------------
// Google OAuth (implemented directly against Google's endpoints; no extra deps).
// ---------------------------------------------------------------------------

const oauthStateCookie = "syh_oauth_state"
const refCookieName = "syh_ref"
const anonCookieName = "syh_anon"

func (a *app) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r), 30, 10*time.Minute) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	if !a.creds.configured() {
		http.Error(w, tr(langOf(r), "err_not_config"), http.StatusServiceUnavailable)
		return
	}
	googleID, _ := a.creds.get()
	state := randomHex(16)
	http.SetCookie(w, &http.Cookie{
		Name: oauthStateCookie, Value: state, Path: "/", MaxAge: 600,
		HttpOnly: true, Secure: a.cfg.cookieSecure(), SameSite: http.SameSiteLaxMode,
	})
	q := url.Values{
		"client_id":     {googleID},
		"redirect_uri":  {a.cfg.redirectURI()},
		"response_type": {"code"},
		"scope":         {"openid profile"},
		"state":         {state},
		"prompt":        {"select_account"},
	}
	http.Redirect(w, r, "https://accounts.google.com/o/oauth2/v2/auth?"+q.Encode(), http.StatusFound)
}

func (a *app) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r), 30, 10*time.Minute) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	if !a.creds.configured() {
		http.Error(w, tr(langOf(r), "err_not_config"), http.StatusServiceUnavailable)
		return
	}
	googleID, googleSecret := a.creds.get()
	stateCk, err := r.Cookie(oauthStateCookie)
	if err != nil || stateCk.Value == "" || stateCk.Value != r.URL.Query().Get("state") {
		http.Error(w, tr(langOf(r), "err_signin_expired"), http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, tr(langOf(r), "err_signin_cancelled"), http.StatusBadRequest)
		return
	}
	// Exchange the code for tokens.
	form := url.Values{
		"code":          {code},
		"client_id":     {googleID},
		"client_secret": {googleSecret},
		"redirect_uri":  {a.cfg.redirectURI()},
		"grant_type":    {"authorization_code"},
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.PostForm("https://oauth2.googleapis.com/token", form)
	if err != nil {
		http.Error(w, tr(langOf(r), "err_reach_google"), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		http.Error(w, tr(langOf(r), "err_google_failed"), http.StatusBadGateway)
		return
	}
	// Fetch the stable user id (sub) from userinfo.
	req, _ := http.NewRequest("GET", "https://openidconnect.googleapis.com/v1/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	uresp, err := client.Do(req)
	if err != nil {
		http.Error(w, tr(langOf(r), "err_reach_google"), http.StatusBadGateway)
		return
	}
	defer uresp.Body.Close()
	var info struct {
		Sub string `json:"sub"`
	}
	if err := json.NewDecoder(uresp.Body).Decode(&info); err != nil || info.Sub == "" {
		http.Error(w, tr(langOf(r), "err_google_failed"), http.StatusBadGateway)
		return
	}

	a.finishLogin(w, r, info.Sub)
}

// finishLogin is the shared tail of every OAuth callback: find or create
// the user row for the provider identity key, record the referrer, set the
// session cookie and send the user to name setup or the Space. Google
// identities are the bare Google sub; GitHub identities are "gh:<id>".
func (a *app) finishLogin(w http.ResponseWriter, r *http.Request, identity string) {
	// Create the user row on first login; remember who referred them.
	isNew := false
	u, err := getUserBySub(a.db, identity)
	if err != nil {
		http.Error(w, tr(langOf(r), "err_server"), http.StatusInternalServerError)
		return
	}
	if u == nil {
		isNew = true
		if _, err := a.db.Exec(`INSERT INTO users(google_sub, ref_code, created_at) VALUES(?,?,?)`,
			identity, randomHex(5), time.Now().Unix()); err != nil {
			http.Error(w, tr(langOf(r), "err_server"), http.StatusInternalServerError)
			return
		}
		u, err = getUserBySub(a.db, identity)
		if err != nil || u == nil {
			http.Error(w, tr(langOf(r), "err_server"), http.StatusInternalServerError)
			return
		}
		if refCk, err := r.Cookie(refCookieName); err == nil && refCk.Value != "" {
			var referrerID int64
			err := a.db.QueryRow(`SELECT id FROM users WHERE ref_code=?`, refCk.Value).Scan(&referrerID)
			if err == nil && referrerID != u.ID {
				_, _ = a.db.Exec(`INSERT OR IGNORE INTO referrals(invitee_id, referrer_id) VALUES(?,?)`,
					u.ID, referrerID)
			}
		}
	}
	_ = isNew
	a.setSessionCookie(w, identity)
	if u.Name == "" {
		http.Redirect(w, r, "/setup", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

// ---------------------------------------------------------------------------
// GitHub OAuth (same shape as Google's; no scope is requested, so the token
// only ever reads the public profile — of which we keep just the numeric
// account id, as the identity key "gh:<id>").
// ---------------------------------------------------------------------------

func (a *app) handleGitHubLogin(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r), 30, 10*time.Minute) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	if !a.ghCreds.configured() {
		http.Error(w, tr(langOf(r), "err_gh_not_config"), http.StatusServiceUnavailable)
		return
	}
	ghID, _ := a.ghCreds.get()
	state := randomHex(16)
	http.SetCookie(w, &http.Cookie{
		Name: oauthStateCookie, Value: state, Path: "/", MaxAge: 600,
		HttpOnly: true, Secure: a.cfg.cookieSecure(), SameSite: http.SameSiteLaxMode,
	})
	q := url.Values{
		"client_id":    {ghID},
		"redirect_uri": {a.cfg.githubRedirectURI()},
		"state":        {state},
	}
	http.Redirect(w, r, "https://github.com/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

func (a *app) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r), 30, 10*time.Minute) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	if !a.ghCreds.configured() {
		http.Error(w, tr(langOf(r), "err_gh_not_config"), http.StatusServiceUnavailable)
		return
	}
	ghID, ghSecret := a.ghCreds.get()
	stateCk, err := r.Cookie(oauthStateCookie)
	if err != nil || stateCk.Value == "" || stateCk.Value != r.URL.Query().Get("state") {
		http.Error(w, tr(langOf(r), "err_signin_expired"), http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, tr(langOf(r), "err_signin_cancelled"), http.StatusBadRequest)
		return
	}
	// Exchange the code for an access token.
	form := url.Values{
		"client_id":     {ghID},
		"client_secret": {ghSecret},
		"code":          {code},
		"redirect_uri":  {a.cfg.githubRedirectURI()},
	}
	client := &http.Client{Timeout: 15 * time.Second}
	req, _ := http.NewRequest("POST", "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, tr(langOf(r), "err_reach_github"), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		http.Error(w, tr(langOf(r), "err_github_failed"), http.StatusBadGateway)
		return
	}
	// Fetch the stable numeric account id.
	req2, _ := http.NewRequest("GET", "https://api.github.com/user", nil)
	req2.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req2.Header.Set("Accept", "application/vnd.github+json")
	req2.Header.Set("User-Agent", "SeeYouHere")
	uresp, err := client.Do(req2)
	if err != nil {
		http.Error(w, tr(langOf(r), "err_reach_github"), http.StatusBadGateway)
		return
	}
	defer uresp.Body.Close()
	var info struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(uresp.Body).Decode(&info); err != nil || info.ID == 0 {
		http.Error(w, tr(langOf(r), "err_github_failed"), http.StatusBadGateway)
		return
	}
	a.finishLogin(w, r, "gh:"+strconv.FormatInt(info.ID, 10))
}

// ---------------------------------------------------------------------------
// Guest mode: no sign-in at all. The site invents the identity itself —
// sub "guest:<random>", display name "Guest N" (N = running guest count) —
// and the session cookie is the only thing that remembers it; clear the
// cookie and that guest is gone for good. Guests follow the same rules
// (check-in, daily quota, taps) but never earn points: a tap BY a guest
// does not mint points for the recipient, and a tap ON a guest does not
// mint points for the guest. Every tap is still recorded in the taps
// table, so the corner-number signal works exactly the same.
// ---------------------------------------------------------------------------

func isGuestSub(sub string) bool { return strings.HasPrefix(sub, "guest:") }

func (a *app) handleGuestEnter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if a.currentUser(r) != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	ip := clientIP(r)
	if !a.limiter.allow(ip, 30, 10*time.Minute) || !a.limiter.allow("guest:"+ip, 10, 24*time.Hour) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	var guests int64
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM users WHERE google_sub LIKE 'guest:%'`).Scan(&guests); err != nil {
		http.Error(w, tr(langOf(r), "err_server"), http.StatusInternalServerError)
		return
	}
	sub := "guest:" + randomHex(16)
	// The guest number is a running count; if that display name is already
	// taken (a registered user picked it first), keep counting up.
	for n := guests + 1; ; n++ {
		name := fmt.Sprintf("Guest %d", n)
		if _, err := a.db.Exec(`INSERT INTO users(google_sub, name, name_key, ref_code, created_at) VALUES(?,?,?,?,?)`,
			sub, name, nameKeyOf(name), randomHex(5), time.Now().Unix()); err == nil {
			break
		}
		if n > guests+1000 {
			http.Error(w, tr(langOf(r), "err_server"), http.StatusInternalServerError)
			return
		}
	}
	a.setSessionCookie(w, sub)
	http.Redirect(w, r, "/", http.StatusFound)
}

// ---------------------------------------------------------------------------
// Username + password accounts (2026-12-20, when the site re-aimed at
// Chinese users, for whom Google/GitHub sign-in is unreliable). The
// username IS the display name — same permanence rules as OAuth names.
// Identity key "pw:<name_key>" in the google_sub column, like "gh:<id>"
// and "guest:<random>" before it. No email is collected, so there is no
// password recovery; the register form says so plainly.
// ---------------------------------------------------------------------------

const pwIterations = 600000

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pwIterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pwIterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

func verifyPassword(pw, record string) bool {
	parts := strings.Split(record, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(key, want) == 1
}

// A well-formed record for a password nobody has, so a login attempt for a
// nonexistent username costs the same time as a real one.
var dummyPWRecord, _ = hashPassword(randomHex(16))

type loginData struct {
	ErrorLogin    string
	ErrorRegister string
	Username      string
}

func (a *app) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		a.handlePasswordLogin(w, r)
		return
	}
	if a.currentUser(r) != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	a.render(w, r, "login", loginData{})
}

func (a *app) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r), 30, 10*time.Minute) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	pw := r.FormValue("password")
	sub := "pw:" + nameKeyOf(username)
	var record string
	var banned int
	err := a.db.QueryRow(`SELECT password_hash, banned FROM users WHERE google_sub=?`, sub).Scan(&record, &banned)
	if err != nil || record == "" {
		verifyPassword(pw, dummyPWRecord) // keep the timing uniform
		a.render(w, r, "login", loginData{ErrorLogin: tr(langOf(r), "err_login"), Username: username})
		return
	}
	if banned != 0 || !verifyPassword(pw, record) {
		a.render(w, r, "login", loginData{ErrorLogin: tr(langOf(r), "err_login"), Username: username})
		return
	}
	a.setSessionCookie(w, sub)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *app) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	ip := clientIP(r)
	if !a.limiter.allow(ip, 30, 10*time.Minute) || !a.limiter.allow("register:"+ip, 10, 24*time.Hour) {
		http.Error(w, tr(langOf(r), "err_too_many"), http.StatusTooManyRequests)
		return
	}
	lang := langOf(r)
	username := strings.TrimSpace(r.FormValue("username"))
	pw := r.FormValue("password")
	fail := func(msg string) {
		a.render(w, r, "login", loginData{ErrorRegister: msg, Username: username})
	}
	if msg := validateName(username); msg != "" {
		fail(msgByEnglish(lang, msg))
		return
	}
	if len([]rune(pw)) < 6 {
		fail(tr(lang, "err_pw_short"))
		return
	}
	if pw != r.FormValue("password2") {
		fail(tr(lang, "err_pw_mismatch"))
		return
	}
	var taken int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM users WHERE name_key=?`, nameKeyOf(username)).Scan(&taken)
	if taken > 0 {
		fail(tr(lang, "msg_taken"))
		return
	}
	record, err := hashPassword(pw)
	if err != nil {
		http.Error(w, tr(lang, "err_server"), http.StatusInternalServerError)
		return
	}
	sub := "pw:" + nameKeyOf(username)
	res, err := a.db.Exec(`INSERT INTO users(google_sub, name, name_key, password_hash, ref_code, created_at) VALUES(?,?,?,?,?,?)`,
		sub, username, nameKeyOf(username), record, randomHex(5), time.Now().Unix())
	if err != nil { // most likely the unique name_key index: lost a race
		fail(tr(lang, "msg_taken"))
		return
	}
	if refCk, err := r.Cookie(refCookieName); err == nil && refCk.Value != "" {
		if newID, err := res.LastInsertId(); err == nil {
			var referrerID int64
			if err := a.db.QueryRow(`SELECT id FROM users WHERE ref_code=?`, refCk.Value).Scan(&referrerID); err == nil && referrerID != newID {
				_, _ = a.db.Exec(`INSERT OR IGNORE INTO referrals(invitee_id, referrer_id) VALUES(?,?)`, newID, referrerID)
			}
		}
	}
	a.setSessionCookie(w, sub)
	http.Redirect(w, r, "/", http.StatusFound)
}
