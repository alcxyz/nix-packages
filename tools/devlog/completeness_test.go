package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mockSearch(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	waits := searchWaits
	searchWaits = []time.Duration{0, 0}
	t.Cleanup(func() { searchWaits = waits })
}

func TestSearchRetriesUntilComplete(t *testing.T) {
	for _, test := range []struct {
		name, first string
		complete    int // the attempt that answers in full
		calls       int
		ok          bool
	}{
		{"incomplete once", `echo '{"total_count":1,"incomplete_results":true,"items":[]}'`, 2, 2, true},
		{"command fails once", `exit 1`, 2, 2, true},
		{"last attempt answers", `exit 1`, 3, 3, true},
		{"attempts used up", `exit 1`, 4, 3, false},
		{"too many results", `echo '{"total_count":1001,"incomplete_results":false,"items":[]}'`, 2, 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			mockSearch(t, fmt.Sprintf(`echo >> %q
if [ "$(wc -l < %q)" -lt %d ]; then %s; exit; fi
echo '{"total_count":1,"incomplete_results":false,"items":[{"sha":"one"}]}'`, calls, calls, test.complete, test.first))
			out, err := completeSearch("commits", "synthetic")
			if (err == nil) != test.ok || test.ok != strings.Contains(out, "one") {
				t.Errorf("got %q, %v", out, err)
			}
			data, err := os.ReadFile(calls)
			if err != nil || len(data) != test.calls {
				t.Errorf("%d calls, %v; want %d", len(data), err, test.calls)
			}
		})
	}
}

func TestSearchPaginatesAndChecksCompleteness(t *testing.T) {
	mockSearch(t, `case "$2" in
 *page=1) echo '{"total_count":2,"incomplete_results":false,"items":[{"sha":"one"}]}' ;;
 *page=2) echo '{"total_count":2,"incomplete_results":false,"items":[{"sha":"two"}]}' ;;
 *) exit 98 ;;
esac`)
	out, err := completeSearch("commits", "synthetic")
	if err != nil || !strings.Contains(out, "two") {
		t.Fatalf("%s: %v", out, err)
	}
	for _, body := range []string{
		`echo '{"total_count":2,"incomplete_results":true,"items":[]}'`,
		`echo '{"total_count":1001,"incomplete_results":false,"items":[]}'`,
		`echo '{"total_count":2,"incomplete_results":false,"items":[]}'`,
		`echo '{"total_count":2,"incomplete_results":false,"items":[{"sha":"one"}]}'`,
		`echo '{"items":[]}'`,
	} {
		mockSearch(t, body)
		if _, err := completeSearch("commits", "synthetic"); err == nil {
			t.Fatalf("incomplete result accepted: %s", body)
		}
	}
}

func TestDailyDoesNotPersistFailedConfiguredSource(t *testing.T) {
	for _, source := range []string{"commits", "pr", "issue"} {
		mockSearch(t, `case "$2" in
 *search/commits*) kind=commits ;;
 *type:pr*) kind=pr ;;
 *) kind=issue ;;
esac
if [ "$kind" = "$FAIL_SOURCE" ]; then exit 1; fi
echo '{"total_count":0,"incomplete_results":false,"items":[]}'`)
		t.Setenv("FAIL_SOURCE", source)
		repo := t.TempDir()
		date := time.Date(2026, 10, 3, 0, 0, 0, 0, time.Local)
		if generated, err := generateDaily(repo, date, activitySources{ghUser: "synthetic"}); err == nil || generated {
			t.Fatalf("%s failure accepted", source)
		}
		if _, err := os.Stat(filepath.Join(repo, "devlog", "2026-10-03.md")); !os.IsNotExist(err) {
			t.Fatal("incomplete day persisted")
		}
	}
}

func TestComparePaginationAndTruncation(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("page") {
			case "1":
				fmt.Fprint(w, `{"commits":[{"sha":"one"}]}`)
			case "2":
				if truncated {
					fmt.Fprint(w, `{"commits":[]}`)
				} else {
					fmt.Fprint(w, `{"commits":[{"sha":"two"}]}`)
				}
			default:
				t.Errorf("unexpected page %s", r.URL)
				fmt.Fprint(w, `{"commits":[]}`)
			}
		}))
		client := &forgejoClient{baseURL: srv.URL, users: []string{"fixture"}, http: srv.Client()}
		commits, err := client.fetchPushCommits("example/repo", "base...head", "head", 2)
		srv.Close()
		if truncated && err == nil {
			t.Fatal("truncated compare accepted")
		}
		if !truncated && (err != nil || len(commits) != 2) {
			t.Fatalf("paginated compare: %v, %v", commits, err)
		}
	}
}

func TestGitHubItemsIncludeApp(t *testing.T) {
	date := time.Date(2026, 10, 3, 0, 0, 0, 0, time.Local)
	updated := date.Add(12 * time.Hour).UTC().Format(time.RFC3339)
	item := func(n int, title string) string {
		return fmt.Sprintf(`{"url":"u%d","number":%d,"title":%q,"state":"open","repository_url":"https://api.github.com/repos/o/r","updated_at":%q}`, n, n, title, updated)
	}
	mockSearch(t, fmt.Sprintf(`case "$2" in
 *author:app/agent+type:pr*) echo '{"total_count":1,"incomplete_results":false,"items":[%s]}' ;;
 *author:user+type:pr*) echo '{"total_count":1,"incomplete_results":false,"items":[%s]}' ;;
 *) exit 98 ;;
esac`, item(2, "Agent PR"), item(1, "Own PR")))

	src := activitySources{ghUser: "user", ghApp: "agent"}
	got, err := src.fetchGitHubItems(date, "pr")
	if want := "- [r] #1 Own PR (open)\n- [r] #2 Agent PR (open)"; err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
	src.ghApp = ""
	if got, err := src.fetchGitHubItems(date, "pr"); err != nil || got != "- [r] #1 Own PR (open)" {
		t.Errorf("without app: %q, %v", got, err)
	}

	// An incomplete App search fails like the user's own.
	mockSearch(t, `case "$2" in
 *author:app/*) echo '{"total_count":1,"incomplete_results":true,"items":[]}' ;;
 *) echo '{"total_count":0,"incomplete_results":false,"items":[]}' ;;
esac`)
	src.ghApp = "agent"
	if _, err := src.fetchGitHubItems(date, "pr"); err == nil {
		t.Error("expected an incomplete App search to fail")
	}
}
