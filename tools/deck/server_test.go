package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"path/filepath"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestSecurityHeadersAndRoutes(t *testing.T) {
	h, _ := newConsentServer(t)
	rec := get(t, h, "/consent/")
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"script-src 'self'", "frame-ancestors 'none'", "default-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Error("CSP allows inline code")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing headers")
	}
	// no-referrer would make browsers send "Origin: null" on a post.
	if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy %q", got)
	}
	if rec := get(t, h, "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("healthz %d", rec.Code)
	}
	if rec := get(t, h, "/static/deck.css"); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "css") {
		t.Errorf("static css %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := get(t, h, "/"); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/consent/" {
		t.Errorf("/ %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	// The pages of before are gone.
	for _, p := range []string{"/elsewhere", "/threads/", "/backlog/", "/live/", "/nav.json"} {
		if rec := get(t, h, p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	for _, action := range []string{"approve", "deny"} {
		path := "/consent/" + consentTestID + "/" + action
		for _, method := range []string{"GET", "HEAD", "PUT", "DELETE"} {
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Origin", "https://deck.example.com")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: got %d, want 405", method, path, rec.Code)
			}
		}
	}
}

func TestAuthAppliesToEveryRouteButHealthz(t *testing.T) {
	d, _ := newTestDeck(t)
	d.cfg.Consent = &ConsentConfig{SpoolDir: t.TempDir()}
	ti := newTestIssuer(t)
	auth := newAuthenticator(AuthConfig{Issuer: ti.srv.URL, ClientID: "deck-client", Group: "deck-users"}, ti.srv.Client(), quietLog())
	h, err := newHandler(d, auth, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", "/consent/", "/consent/enroll", "/consent/" + consentTestID, "/consent/" + consentTestID + "/request", "/consent/" + consentTestID + "/status", "/static/deck.css", "/elsewhere", "//consent/", "/consent//" + consentTestID, "/healthz/"} {
		if rec := get(t, h, p); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d", p, rec.Code)
		}
	}
	for _, path := range []string{"/consent/" + consentTestID + "/approve", "/consent/" + consentTestID + "/deny", "/consent//" + consentTestID + "/deny"} {
		if rec := postJSON(h, path, "{}", "https://deck.example.com"); rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s without a token: %d", path, rec.Code)
		}
	}
	if rec := get(t, h, "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("healthz %d", rec.Code)
	}
	req := httptest.NewRequest("GET", "/consent/", nil)
	req.Header.Set("Authorization", "Bearer "+ti.sign(t, ti.key, ti.claims(nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("with a valid token: %d", rec.Code)
	}
}

func TestThreadLinkEscapesSegments(t *testing.T) {
	in := InstanceConfig{WebURL: "https://t3.example.com"}
	if got := threadLink(in, "env/1", "a:b%c"); got != "https://t3.example.com/env%2F1/a:b%25c" {
		t.Fatalf("link %s", got)
	}
	if got := threadLink(in, "", "x"); got != "https://t3.example.com/" {
		t.Fatalf("link without environment %s", got)
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	good := `publicOrigin = "https://deck.example.com/"
[auth]
issuer = "https://id.example.com"
clientID = "deck"
group = "deck-users"
[[threads.instance]]
name = "main"
db = "/var/lib/example/state.sqlite"
webURL = "https://t3.example.com"
[report]
url = "https://collect.example.com/v1/threads"
tokenFile = "/run/example/token"
instances = ["main"]
`
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:3775" || cfg.PublicOrigin != "https://deck.example.com" ||
		cfg.Threads.WindowDays != 3 || *cfg.Threads.QuietMinutes != 10 || *cfg.Threads.SummaryIntervalMinutes != 360 || cfg.Threads.RefreshConcurrency != 2 ||
		cfg.Threads.CallsPerHour != 60 || cfg.Threads.SummaryRole != "light" || cfg.Commands.Messages != "t3-thread-messages" || cfg.Threads.Instances[0].Label != "main" {
		t.Fatalf("defaults: %+v", cfg)
	}
	if err := cfg.validateAuth(false); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"unknown key":         good + "\nbogus = 1\n",
		"the pages of before": "contentDir = \"/srv/pages\"\n" + good,
		"the roles of before": strings.Replace(good, "[[threads.instance]]", "[threads]\nsummaryRoles = [\"light\"]\n[[threads.instance]]", 1),
		"a role with a space": strings.Replace(good, "[[threads.instance]]", "[threads]\nsummaryRole = \"light \"\n[[threads.instance]]", 1),
		"nothing to do":       strings.Split(good, "[[threads.instance]]")[0],
		"threads for no one":  strings.Split(good, "[report]")[0],
		"bad origin":          strings.Replace(good, "https://deck.example.com/", "https://deck.example.com/threads", 1),
		"bad web url":         strings.Replace(good, "https://t3.example.com", "javascript:alert(1)", 1),
		"duplicate":           good + "[[threads.instance]]\nname = \"main\"\ndb = \"x\"\nwebURL = \"https://t3.example.com\"\n",
		"bad name":            strings.Replace(good, `name = "main"`, `name = "Main/1"`, 1),
		"negative budget":     strings.Replace(good, "[[threads.instance]]", "[threads]\ncallsPerHour = -1\n[[threads.instance]]", 1),
		"no db":               strings.Replace(good, `db = "/var/lib/example/state.sqlite"`, ``, 1),
	}
	for name, content := range bad {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOriginNormalization(t *testing.T) {
	for in, want := range map[string]string{
		"https://deck.example.com":      "https://deck.example.com",
		"HTTPS://Deck.Example.COM/":     "https://deck.example.com",
		"https://deck.example.com:443":  "https://deck.example.com",
		"http://127.0.0.1:80":           "http://127.0.0.1",
		"http://127.0.0.1:3775":         "http://127.0.0.1:3775",
		"https://deck.example.com:8443": "https://deck.example.com:8443",
		"http://[::1]:3775":             "http://[::1]:3775",
	} {
		got, ok := normalizeOrigin(in)
		if !ok || got != want {
			t.Errorf("%s: got %q %v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "null", "deck.example.com", "ftp://deck.example.com", "https://deck.example.com/x", "https://u@deck.example.com", "https://deck.example.com?q"} {
		if _, ok := normalizeOrigin(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}

	cfg := testConfig(t)
	cfg.PublicOrigin = "HTTPS://Deck.Example.com:443/"
	if err := cfg.normalize(); err != nil || cfg.PublicOrigin != "https://deck.example.com" {
		t.Fatalf("config origin %q, %v", cfg.PublicOrigin, err)
	}
	h := sameOrigin(cfg.PublicOrigin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	req := httptest.NewRequest("POST", "/consent/x/approve", nil)
	req.Header.Set("Origin", "https://DECK.example.com:443")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot {
		t.Fatalf("an equivalent Origin was refused: %d", rec.Code)
	}
}

func TestQuietMinutesConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := `publicOrigin = "https://deck.example.com"
[threads]
quietMinutes = 0
[[threads.instance]]
name = "main"
db = "/var/lib/example/state.sqlite"
webURL = "https://t3.example.com"
[report]
url = "https://collect.example.com/v1/threads"
tokenFile = "/run/example/token"
instances = ["main"]
`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if *c.Threads.QuietMinutes != 0 {
		t.Fatalf("quietMinutes = 0 became %d", *c.Threads.QuietMinutes)
	}
}

func TestServeBindsBeforeStartingWork(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	t.Setenv("DECK_ARGS_LOG", argsLog)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	path := filepath.Join(dir, "config.toml")
	config := `listen = "` + busy.Addr().String() + `"
publicOrigin = "https://deck.example.com"
[commands]
inventory = "` + fakeBin(t, "t3-thread-inventory") + `"
status = "` + fakeBin(t, "t3-thread-status") + `"
[[threads.instance]]
name = "main"
db = "/var/lib/example/state.sqlite"
webURL = "https://t3.example.com"
[report]
url = "https://collect.example.com/v1/threads"
tokenFile = "/run/example/token"
instances = ["main"]
`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := serve([]string{"-config", path, "-dev-no-auth"}); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("serve on a busy address: %v", err)
	}
	if args := readArgs(t, argsLog); len(args) != 0 {
		t.Fatalf("commands ran although deck could not listen: %v", args)
	}
}
