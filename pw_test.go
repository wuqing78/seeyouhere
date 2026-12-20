package main

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func testAppWithTemplates(t *testing.T) *app {
	t.Helper()
	a := testApp(t)
	a.tmpls = map[string]*template.Template{}
	for _, lang := range []string{"en", "zh"} {
		lang := lang
		tmpl, err := template.New("").Funcs(template.FuncMap{
			"comma":   comma,
			"curlang": func() string { return lang },
			"tr":      func(key string) string { return tr(lang, key) },
			"trf":     func(key string, args ...any) string { return trf(lang, key, args...) },
		}).ParseFS(templatesFS, "templates/*.html")
		if err != nil {
			t.Fatalf("parse templates (%s): %v", lang, err)
		}
		a.tmpls[lang] = tmpl
	}
	return a
}

func postForm(a *app, path string, form url.Values, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	switch path {
	case "/register":
		a.handleRegister(rec, req)
	case "/login":
		a.handlePasswordLogin(rec, req)
	}
	return rec
}

func sessionCookieOf(rec *httptest.ResponseRecorder) string {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c.Value
		}
	}
	return ""
}

func TestPasswordAccounts(t *testing.T) {
	a := testAppWithTemplates(t)

	// Register: username becomes the permanent display name.
	rec := postForm(a, "/register", url.Values{
		"username": {"海盐"}, "password": {"secret1"}, "password2": {"secret1"},
	}, "10.0.0.1")
	if rec.Code != http.StatusFound {
		t.Fatalf("register: status %d, body %s", rec.Code, rec.Body.String())
	}
	cookie := sessionCookieOf(rec)
	if cookie == "" {
		t.Fatal("register: no session cookie")
	}
	sub := a.sessionSub(&http.Request{Header: http.Header{"Cookie": {sessionCookieName + "=" + cookie}}})
	u, err := getUserBySub(a.db, sub)
	if err != nil || u == nil || u.Name != "海盐" {
		t.Fatalf("register: user = %+v, err %v", u, err)
	}
	if sub != "pw:海盐" {
		t.Fatalf("register: sub = %q, want pw:海盐", sub)
	}

	// Duplicate name (any case) is refused.
	rec = postForm(a, "/register", url.Values{
		"username": {"海盐"}, "password": {"secret2"}, "password2": {"secret2"},
	}, "10.0.0.2")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "已经有人用了") {
		t.Fatalf("duplicate register: status %d", rec.Code)
	}

	// Short password and mismatched confirmation are refused.
	rec = postForm(a, "/register", url.Values{
		"username": {"Wren"}, "password": {"12345"}, "password2": {"12345"},
	}, "10.0.0.3")
	if !strings.Contains(rec.Body.String(), "密码至少 6 位") {
		t.Fatalf("short password: body missing error")
	}
	rec = postForm(a, "/register", url.Values{
		"username": {"Wren"}, "password": {"secret1"}, "password2": {"secret2"},
	}, "10.0.0.3")
	if !strings.Contains(rec.Body.String(), "两次输入的密码不一样") {
		t.Fatalf("mismatched password: body missing error")
	}

	// Login with the right password works; wrong password and unknown
	// username get the same generic error and no session.
	rec = postForm(a, "/login", url.Values{
		"username": {"海盐"}, "password": {"secret1"},
	}, "10.0.0.4")
	if rec.Code != http.StatusFound || sessionCookieOf(rec) == "" {
		t.Fatalf("login: status %d", rec.Code)
	}
	rec = postForm(a, "/login", url.Values{
		"username": {"海盐"}, "password": {"wrong-pass"},
	}, "10.0.0.4")
	if rec.Code != http.StatusOK || sessionCookieOf(rec) != "" ||
		!strings.Contains(rec.Body.String(), "用户名或密码不对") {
		t.Fatalf("wrong-password login: status %d", rec.Code)
	}
	rec = postForm(a, "/login", url.Values{
		"username": {"不存在的人"}, "password": {"secret1"},
	}, "10.0.0.4")
	if rec.Code != http.StatusOK || sessionCookieOf(rec) != "" ||
		!strings.Contains(rec.Body.String(), "用户名或密码不对") {
		t.Fatalf("unknown-user login: status %d", rec.Code)
	}
}
