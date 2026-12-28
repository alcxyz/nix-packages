package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const testReportToken = "report-token-7f3a"

// fakeThreads is what the fake adapter commands say. set writes it, so a
// test can change the threads between two refreshes.
type fakeThreads struct {
	t   *testing.T
	dir string
}

type fakeThread struct {
	id, group, idleSince, settledAt, lastUserAt string
	// more is merged into the thread's row.
	more map[string]any
}

func (f fakeThreads) set(threads ...fakeThread) {
	f.t.Helper()
	var inventory, status, grouped []map[string]any
	for _, th := range threads {
		row := map[string]any{
			"threadId": th.id, "project": "widgets", "title": "Thread " + th.id, "bucket": "unsettled",
			"createdAt": "2026-10-18T08:00:00Z", "updatedAt": "2026-10-20T09:00:00Z", "group": th.group,
		}
		if th.settledAt != "" {
			row["bucket"], row["settledAt"] = "recently-settled", th.settledAt
		}
		for k, v := range th.more {
			row[k] = v
		}
		inventory = append(inventory, row)
		status = append(status, map[string]any{"threadId": th.id, "idleSince": th.idleSince, "lastUserAt": th.lastUserAt})
		// The real command leaves these out.
		short := map[string]any{}
		for k, v := range row {
			if k != "createdAt" && k != "snoozedUntil" {
				short[k] = v
			}
		}
		grouped = append(grouped, short)
	}
	f.write("inventory", map[string]any{"environmentId": "env-1", "threads": inventory})
	f.write("status", map[string]any{"threads": status})
	f.write("group", map[string]any{"sections": []map[string]any{{"key": "all", "threads": grouped}}})
}

func (f fakeThreads) write(name string, v any) {
	f.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, name+".json"), data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// script replaces a fake command. It can use $dir, where the answers are,
// and "$@".
func (f fakeThreads) script(name, body string) string {
	f.t.Helper()
	p := filepath.Join(f.dir, name)
	text := "#!/bin/sh\ndir='" + f.dir + "'\nprintf '%s\\n' \"" + name + " $*\" >> \"$dir/calls\"\n" + body + "\n"
	if err := os.WriteFile(p, []byte(text), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// calls are the actions the commands were asked for, without the reads.
func (f fakeThreads) calls() []string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	calls := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "settle ") || strings.HasPrefix(line, "ack ") {
			calls = append(calls, line)
		}
	}
	return calls
}

// receiver stands for the service that gets the reports.
type receiver struct {
	t       *testing.T
	reports []map[string]any
	bodies  []string
	auth    []string
	// asks answers the next report, once.
	asks   []reportAsk
	status int
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPut || r.URL.Path != "/v1/report" {
		rc.t.Errorf("%s %s, %v", r.Method, r.URL.Path, err)
	}
	rc.auth = append(rc.auth, r.Header.Get("Authorization"))
	if rc.status != 0 {
		http.Error(w, "item 1: title is missing", rc.status)
		return
	}
	var rep map[string]any
	if err := json.Unmarshal(body, &rep); err != nil {
		rc.t.Errorf("report: %v", err)
	}
	rc.reports = append(rc.reports, rep)
	rc.bodies = append(rc.bodies, string(body))
	if len(rc.asks) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"asks": rc.asks})
	rc.asks = nil
}

type reportTest struct {
	*reporter
	fakeThreads
	recv *receiver
	logs *bytes.Buffer
}

// newReportTest gives a deck with the instances "main", which is reported,
// and "other", which is not.
func newReportTest(t *testing.T) reportTest {
	t.Helper()
	d, _ := newTestDeck(t)
	f := fakeThreads{t, t.TempDir()}
	recv := &receiver{t: t}
	srv := httptest.NewServer(recv)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(testReportToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := d.cfg
	cfg.Threads.Instances = append([]InstanceConfig(nil), cfg.Threads.Instances...)
	cfg.Threads.Instances = append(cfg.Threads.Instances, InstanceConfig{Name: "other", DB: "/var/lib/example/other.sqlite", WebURL: "https://other.example.com"})
	cfg.Commands = CommandsConfig{
		Inventory: f.script("inventory", `cat "$dir/inventory.json"`),
		Status:    f.script("status", `cat "$dir/status.json"`),
		Group:     f.script("group", `cat "$dir/group.json"`),
		Ack:       f.script("ack", ""),
		Settle:    f.script("settle", ""),
	}
	cfg.Report = &ReportConfig{URL: srv.URL + "/v1/report", TokenFile: token, Instances: []string{"main"}}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	d = newDeck(cfg, d.cache, d.models, nil, slog.New(slog.NewTextHandler(logs, nil)))
	d.now = func() time.Time { return testClock }
	return reportTest{newReporter(d), f, recv, logs}
}

// read refreshes the facts of main.
func (rt reportTest) read() {
	rt.t.Helper()
	if err := rt.deck.refreshFacts(context.Background(), rt.deck.cfg.Threads.Instances[0], 0); err != nil {
		rt.t.Fatal(err)
	}
}

func (rt reportTest) current() threadReport {
	rt.t.Helper()
	rep, _, err := rt.deck.threadReport(rt.cfg)
	if err != nil {
		rt.t.Fatal(err)
	}
	return rep
}

func at(s string) time.Time {
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return v
}

func TestReportContent(t *testing.T) {
	rt := newReportTest(t)
	rt.set(
		fakeThread{id: "run", group: "agent", more: map[string]any{"nextAction": "Agent merges after CI"}},
		fakeThread{id: "bg", group: "waiting", more: map[string]any{"waitingOn": []map[string]any{{"kind": "command", "description": "the test suite"}}}},
		fakeThread{id: "ask", group: "user", idleSince: "2026-10-20T09:30:00Z", more: map[string]any{
			"title": "Pick\n a layout", "nextAction": "Pick A or B.", "actionKind": "decide", "goal": "A new page", "progressPct": 60,
			"done": []string{"Drew both"}, "remaining": []string{"Build it"}, "blocker": "Your answer",
			"prs": []map[string]any{{"url": "https://git.example.com/acme/widgets/pulls/7", "state": "open"}},
		}},
		fakeThread{id: "nap", group: "user", more: map[string]any{"snoozedUntil": "2026-10-21T08:00:00Z"}},
		fakeThread{id: "woke", group: "user", more: map[string]any{"snoozedUntil": "2026-10-20T08:00:00Z"}},
		fakeThread{id: "quiet", group: "stalled", idleSince: "2026-10-20T07:00:00Z", more: map[string]any{"facts": map[string]any{"stallReasons": []string{"idle 5h", "unpushed commits"}}}},
		fakeThread{id: "fin1", group: "settle", idleSince: "2026-10-20T06:00:00Z", more: map[string]any{"done": []string{"Merged it", "Checked it"}}},
		fakeThread{id: "fin2", group: "settle", idleSince: "2026-10-19T06:00:00Z", more: map[string]any{"facts": map[string]any{"settle": map[string]any{"line": "Settle: ready"}}}},
		fakeThread{id: "open", group: "settled-open", settledAt: "2026-10-20T05:00:00Z", more: map[string]any{"facts": map[string]any{"settle": map[string]any{"leftForYou": []string{"Run it once"}}}}},
		fakeThread{id: "over", group: "settled-done", settledAt: "2026-10-20T04:00:00Z"},
	)
	rt.read()
	rep := rt.current()

	if rep.Version != 1 || rep.ValidMinutes != 15 || !rep.MadeAt.Equal(testClock) {
		t.Errorf("version %d, valid %d, made %s", rep.Version, rep.ValidMinutes, rep.MadeAt)
	}
	type short struct{ ID, State, Ask, Since string }
	var got []short
	for _, th := range rep.Threads {
		got = append(got, short{th.ID, th.State, th.Ask, th.Since.Format(time.RFC3339)})
		if want := "https://t3.example.com/env-1/" + strings.TrimPrefix(th.ID, "main:"); th.Link != want {
			t.Errorf("%s links to %s", th.ID, th.Link)
		}
		if canAsk := th.State == "settle" || th.State == "settled"; canAsk != (th.Mark != "") {
			t.Errorf("%s has the mark %q", th.ID, th.Mark)
		}
	}
	want := []short{
		{"main:ask", "waiting", "Pick A or B.", "2026-10-20T09:30:00Z"},
		{"main:nap", "waiting", "It waits for you, but does not say what for", "2026-10-20T09:00:00Z"},
		{"main:woke", "waiting", "It waits for you, but does not say what for", "2026-10-20T09:00:00Z"},
		{"main:quiet", "stalled", "It stopped with work left: idle 5h, unpushed commits", "2026-10-20T07:00:00Z"},
		{"main:fin1", "settle", "Merged it; Checked it", "2026-10-20T06:00:00Z"},
		{"main:fin2", "settle", "Settle: ready", "2026-10-19T06:00:00Z"},
		{"main:open", "settled", "Left for you: Run it once", "2026-10-20T05:00:00Z"},
		{"main:run", "running", "Agent merges after CI", "2026-10-18T08:00:00Z"},
		{"main:bg", "running", "the test suite", "2026-10-18T08:00:00Z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("threads:\n got %v\nwant %v", got, want)
	}
	if fin := rep.Threads[4]; len(fin.Facts) != 0 {
		t.Errorf("facts of a finished thread: %v", fin.Facts)
	}
	facts := [][2]string{
		{"Goal", "A new page"}, {"Progress", "60 %"}, {"Done", "Drew both"}, {"Left", "Build it"},
		{"Blocked by", "Your answer"}, {"Pull request", "#7, open"},
	}
	if ask := rep.Threads[0]; ask.Title != "Pick a layout" || ask.Area != "widgets" || !reflect.DeepEqual(ask.Facts, facts) {
		t.Errorf("thread: %+v", ask)
	}

	items := []reportItem{
		{ID: "stalled", Cause: "2026-10-20T07:00:00Z", From: "Threads", Title: "1 stalled thread", Why: "Thread quiet", Since: at("2026-10-20T07:00:00Z"), Action: "Look", Link: "/threads"},
		{ID: "settle", Cause: "2026-10-20T06:00:00Z", From: "Threads", Title: "2 finished threads to settle", Why: "Thread fin1; Thread fin2", Since: at("2026-10-19T06:00:00Z"), Action: "Look", Link: "/threads"},
		{ID: "settled", Cause: "2026-10-20T05:00:00Z", From: "Threads", Title: "1 settled thread that may not be done", Why: "Thread open", Since: at("2026-10-20T05:00:00Z"), Action: "Look", Link: "/threads"},
		{ID: "thread-main:ask", Cause: "since-2026-10-20T09:30:00Z", From: "Thread", Title: "Pick a layout", Why: "Pick A or B", Needs: true, Since: at("2026-10-20T09:30:00Z"), Action: "Answer", Thread: "main:ask"},
		{ID: "thread-main:woke", Cause: "since-2026-10-20T09:00:00Z", From: "Thread", Title: "Thread woke", Why: "It waits for you, but does not say what for", Needs: true, Since: at("2026-10-20T09:00:00Z"), Action: "Open", Thread: "main:woke"},
	}
	if !reflect.DeepEqual(rep.Items, items) {
		t.Errorf("items:\n got %+v\nwant %+v", rep.Items, items)
	}
}

// The receiver refuses a whole report for one text or ID that does not fit.
func TestReportKeepsToTheLimits(t *testing.T) {
	rt := newReportTest(t)
	long := strings.Repeat("ø ", 3000)
	all := map[string]any{
		"title": long, "project": long, "nextAction": long, "goal": long, "done": []string{long}, "remaining": []string{long}, "blocker": long,
		"prs": []map[string]any{{"url": "https://git.example.com/a/b/" + strings.Repeat("x", 900), "state": "open"}, {"url": "u2", "state": "open"}, {"url": "u3", "state": "open"}, {"url": "u4", "state": "open"}},
	}
	threads := []fakeThread{
		{id: "%odd", group: "user", more: all},
		{id: strings.Repeat("i", 300), group: "settle", more: all},
		{id: "dots", group: "user", more: map[string]any{"title": " ", "nextAction": "..."}},
	}
	for i := range 700 {
		threads = append(threads, fakeThread{id: fmt.Sprintf("t%d", i), group: []string{"agent", "user", "stalled"}[i%3]})
	}
	rt.set(threads...)
	rt.read()
	rep := rt.current()

	if len(rep.Threads) != 500 || len(rep.Items) != 200 {
		t.Errorf("%d threads, %d items", len(rep.Threads), len(rep.Items))
	}
	length := func(what, s string, limit int) {
		t.Helper()
		if n := utf8.RuneCountInString(s); n > limit || strings.TrimSpace(s) == "" {
			t.Errorf("%s has %d characters", what, n)
		}
	}
	ids := map[string]bool{}
	for _, th := range rep.Threads {
		if !reportIDRE.MatchString(th.ID) || ids[th.ID] {
			t.Errorf("thread ID %q", th.ID)
		}
		ids[th.ID] = true
		length("title", th.Title, 200)
		length("area", th.Area, 80)
		if th.Ask != "" {
			length("ask", th.Ask, 2000)
		}
		if len(th.Facts) > 12 {
			t.Errorf("%d facts", len(th.Facts))
		}
		for _, f := range th.Facts {
			length("fact", f[1], 200)
		}
	}
	for _, it := range rep.Items {
		if !reportIDRE.MatchString(it.ID) || it.Thread != "" && !ids[it.Thread] {
			t.Errorf("item %q of thread %q", it.ID, it.Thread)
		}
		length("item title", it.Title, 200)
		length("why", it.Why, 300)
		length("cause", it.Cause, 200)
		length("action", it.Action, 24)
	}
}

// An item the owner dismissed comes back when its cause changes: when a
// thread joins the group, also one that stopped earlier, but not when one
// leaves.
func TestReportGroupCauses(t *testing.T) {
	rt := newReportTest(t)
	first := fakeThread{id: "first", group: "settle", idleSince: "2026-10-20T06:00:00Z"}
	second := fakeThread{id: "second", group: "settle", idleSince: "2026-10-20T07:00:00Z"}
	early := fakeThread{id: "early", group: "settle", idleSince: "2026-10-20T05:00:00Z"}
	now := testClock
	rt.deck.now = func() time.Time { return now }
	cause := func(threads ...fakeThread) string {
		t.Helper()
		now = now.Add(time.Minute)
		rt.set(threads...)
		rt.read()
		rt.pass(context.Background())
		for _, it := range rt.recv.reports[len(rt.recv.reports)-1]["items"].([]any) {
			if it := it.(map[string]any); it["id"] == "settle" {
				return it["cause"].(string)
			}
		}
		return ""
	}
	start := cause(first, second)
	if again := cause(first, second); again != start {
		t.Errorf("nothing changed: %q, then %q", start, again)
	}
	if left := cause(first); left != start {
		t.Errorf("one left: %q, then %q", start, left)
	}
	joined := cause(first, early)
	if joined == start {
		t.Error("one joined that stopped earlier, with the same cause")
	}
	if again := cause(first, early); again != joined {
		t.Errorf("nothing changed: %q, then %q", joined, again)
	}
	first.idleSince = "2026-10-20T08:00:00Z"
	if again := cause(first, early); again == joined {
		t.Error("one ran and stopped again between two reports, with the same cause")
	}
	if none := cause(); none != "" {
		t.Errorf("an empty group has the cause %q", none)
	}
	if back := cause(first); back == joined || back == start || back == "" {
		t.Errorf("one came back with the cause %q", back)
	}
}

// Facts that stop refreshing must look old at the receiver, and threads
// must not vanish because deck does not know them yet.
func TestReportAgeAndMissingFacts(t *testing.T) {
	rt := newReportTest(t)
	rt.set(fakeThread{id: "a", group: "user"})
	rt.pass(context.Background())
	if len(rt.recv.auth) != 0 {
		t.Fatal("sent a report before there were facts")
	}
	rt.read()
	rt.deck.now = func() time.Time { return testClock.Add(time.Hour) }
	rt.script("inventory", "echo broken >&2; exit 1")
	if rt.refresh(context.Background(), rt.deck.cfg.Threads.Instances[0]) {
		t.Fatal("the refresh worked")
	}
	if rep := rt.current(); !rep.MadeAt.Equal(testClock) || len(rep.Threads) != 1 {
		t.Errorf("made at %s with %d threads", rep.MadeAt, len(rep.Threads))
	}

	// With two instances the older facts count, and each thread says where
	// it is.
	other := rt.deck.cfg.Threads.Instances[1]
	rt.cfg.Instances = []string{"other", "main"}
	if _, _, err := rt.deck.threadReport(rt.cfg); !errors.Is(err, errNoFacts) {
		t.Errorf("one instance without facts: %v", err)
	}
	rt.script("inventory", `cat "$dir/inventory.json"`)
	if !rt.refresh(context.Background(), other) {
		t.Fatal("the refresh failed")
	}
	rep := rt.current()
	if !rep.MadeAt.Equal(testClock) || len(rep.Threads) != 2 || rep.Threads[0].ID != "other:a" || rep.Threads[1].ID != "main:a" {
		t.Errorf("report: %+v", rep)
	}
	if want := [][2]string{{"T3 Code", "other"}}; !reflect.DeepEqual(rep.Threads[0].Facts, want) {
		t.Errorf("facts: %v", rep.Threads[0].Facts)
	}
}

func TestReportRefusesAnUnknownGroup(t *testing.T) {
	rt := newReportTest(t)
	rt.set(fakeThread{id: "a", group: "brand-new"})
	rt.read()
	rt.pass(context.Background())
	if len(rt.recv.reports) != 0 || !strings.Contains(rt.logs.String(), "brand-new") {
		t.Errorf("%d reports, log %s", len(rt.recv.reports), rt.logs)
	}
}

// Only the listed instance's threads may leave the host.
func TestReportSendsOnlyListedInstances(t *testing.T) {
	rt := newReportTest(t)
	rt.set(fakeThread{id: "secret-work", group: "user"})
	if !rt.refresh(context.Background(), rt.deck.cfg.Threads.Instances[1]) {
		t.Fatal("the refresh failed")
	}
	rt.set(fakeThread{id: "a", group: "user"})
	rt.read()
	rt.pass(context.Background())
	if len(rt.recv.bodies) != 1 || strings.Contains(rt.recv.bodies[0], "secret-work") || strings.Contains(rt.recv.bodies[0], "other") {
		t.Errorf("sent: %s", rt.recv.bodies)
	}
	if rt.recv.auth[0] != "Bearer "+testReportToken {
		t.Errorf("authorization %q", rt.recv.auth[0])
	}
}

func TestReportFailures(t *testing.T) {
	rt := newReportTest(t)
	rt.set(fakeThread{id: "a", group: "user"})
	rt.read()
	ctx := context.Background()

	rt.recv.status = http.StatusUnprocessableEntity
	rt.pass(ctx)
	rt.pass(ctx)
	if n := strings.Count(rt.logs.String(), "title is missing"); n != 1 {
		t.Errorf("the failure is logged %d times: %s", n, rt.logs)
	}
	rt.recv.status = 0
	rt.pass(ctx)
	if !strings.Contains(rt.logs.String(), "arrived again") {
		t.Errorf("log: %s", rt.logs)
	}

	// A redirect must not take the token to another address.
	elsewhere := false
	to := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere = true }))
	defer to.Close()
	from := httptest.NewServer(http.RedirectHandler(to.URL, http.StatusTemporaryRedirect))
	defer from.Close()
	receiverURL := rt.cfg.URL
	rt.cfg.URL = from.URL
	rt.pass(ctx)
	rt.cfg.URL = receiverURL
	if elsewhere || !strings.Contains(rt.logs.String(), "answered 307") {
		t.Errorf("followed: %v, log %s", elsewhere, rt.logs)
	}

	for _, content := range []string{"", testReportToken + "\n" + testReportToken, testReportToken + " x"} {
		if err := os.WriteFile(rt.cfg.TokenFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.send(ctx, rt.current()); err == nil {
			t.Errorf("sent with the token file %q", content)
		}
		rt.pass(ctx)
	}
	if strings.Contains(rt.logs.String(), testReportToken) {
		t.Error("the token is in the log")
	}
}

func TestReportAsks(t *testing.T) {
	ready := fakeThread{id: "fin", group: "settle", idleSince: "2026-10-20T06:00:00Z"}
	settled := fakeThread{id: "old", group: "settled-open", settledAt: "2026-10-20T05:00:00Z"}
	ctx := context.Background()
	// begin gives a deck that has read both threads, and their marks.
	begin := func(t *testing.T) (reportTest, reportAsk, reportAsk) {
		rt := newReportTest(t)
		rt.set(ready, settled)
		rt.read()
		threads := rt.current().Threads
		return rt, reportAsk{"ask-1", "settle", "main:fin", threads[0].Mark}, reportAsk{"ask-2", "accept", "main:old", threads[1].Mark}
	}
	expect := func(t *testing.T, rt reportTest, calls []string, refused any) {
		t.Helper()
		if got := rt.calls(); !reflect.DeepEqual(got, calls) {
			t.Errorf("calls %q, want %q", got, calls)
		}
		last := rt.recv.reports[len(rt.recv.reports)-1]
		if !reflect.DeepEqual(last["refused"], refused) {
			t.Errorf("refused %v, want %v", last["refused"], refused)
		}
	}
	refusal := func(ask, why string) any { return []any{map[string]any{"ask": ask, "why": why}} }
	settleCall := "settle --db /var/lib/example/state.sqlite fin"
	ackCall := "ack old@2026-10-20T05:00:00Z"

	t.Run("done", func(t *testing.T) {
		rt, settle, accept := begin(t)
		// The commands change what the next read gives.
		after := fakeThreads{t, t.TempDir()}
		after.set()
		rt.script("settle", "cp '"+after.dir+"'/*.json \"$dir\"")
		rt.recv.asks = []reportAsk{settle, accept}
		rt.pass(ctx)
		expect(t, rt, []string{settleCall, ackCall}, nil)
		if len(rt.recv.reports) != 2 || len(rt.recv.reports[1]["threads"].([]any)) != 0 {
			t.Errorf("reports: %v", rt.recv.reports)
		}
	})
	t.Run("changed since", func(t *testing.T) {
		rt, settle, accept := begin(t)
		ran, again := ready, settled
		ran.idleSince, again.settledAt = "2026-10-20T11:00:00Z", "2026-10-20T11:30:00Z"
		rt.set(ran, again)
		rt.recv.asks = []reportAsk{settle, accept}
		rt.pass(ctx)
		expect(t, rt, []string{}, nil)
		if len(rt.recv.reports) != 2 {
			t.Errorf("%d reports, want one with the change at once", len(rt.recv.reports))
		}
	})
	t.Run("working again", func(t *testing.T) {
		rt, settle, _ := begin(t)
		ran := ready
		ran.group = "agent"
		rt.set(ran, settled)
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		expect(t, rt, []string{}, nil)
	})
	t.Run("got a message", func(t *testing.T) {
		rt, settle, _ := begin(t)
		told := ready
		told.lastUserAt = "2026-10-20T11:00:00Z"
		rt.set(told, settled)
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		expect(t, rt, []string{}, nil)
	})
	t.Run("only updatedAt moved", func(t *testing.T) {
		rt, settle, _ := begin(t)
		touched := ready
		touched.more = map[string]any{"updatedAt": "2026-10-20T11:59:00Z"}
		rt.set(touched, settled)
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		if got := rt.calls(); !reflect.DeepEqual(got, []string{settleCall}) {
			t.Errorf("calls %q", got)
		}
	})
	t.Run("the command fails", func(t *testing.T) {
		rt, settle, _ := begin(t)
		rt.script("settle", "echo 'T3 says the thread is working' >&2; exit 1")
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		expect(t, rt, []string{settleCall}, refusal("ask-1", "It failed: T3 says the thread is working"))
		rt.pass(ctx)
		expect(t, rt, []string{settleCall}, nil)
	})
	t.Run("a refusal waits until it arrives", func(t *testing.T) {
		rt, settle, _ := begin(t)
		rt.refused = []reportRefusal{{Ask: settle.ID, Why: "no"}}
		rt.recv.status = http.StatusBadGateway
		rt.pass(ctx)
		rt.recv.status = 0
		rt.pass(ctx)
		expect(t, rt, []string{}, refusal("ask-1", "no"))
	})
	t.Run("done without effect", func(t *testing.T) {
		rt, settle, _ := begin(t)
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		expect(t, rt, []string{settleCall}, refusal("ask-1", "It was done, but the thread still looks the same"))
	})
	t.Run("nothing else", func(t *testing.T) {
		rt, settle, accept := begin(t)
		settle.Do, accept.Do = "delete", "settle"
		rt.recv.asks = []reportAsk{settle, accept, {"ask-3", "settle", "main:unknown", "m"}, {"ask-4", "settle", "other:fin", settle.Mark}, {"ask-5", "settle", "main:fin", ""}}
		rt.pass(ctx)
		why := "This cannot be done to the thread as it is now"
		expect(t, rt, []string{}, []any{map[string]any{"ask": "ask-1", "why": why}, map[string]any{"ask": "ask-2", "why": why}})
	})
	t.Run("facts cannot be read", func(t *testing.T) {
		rt, settle, _ := begin(t)
		rt.script("status", "exit 1")
		rt.recv.asks = []reportAsk{settle}
		rt.pass(ctx)
		expect(t, rt, []string{}, nil)
		if len(rt.recv.reports) != 1 {
			t.Errorf("%d reports", len(rt.recv.reports))
		}
	})
	t.Run("stopped halfway", func(t *testing.T) {
		rt, settle, _ := begin(t)
		stopped, stop := context.WithCancel(ctx)
		defer stop()
		rt.script("settle", `touch "$dir/started"; exec sleep 600`)
		go func() {
			for {
				if _, err := os.Stat(filepath.Join(rt.dir, "started")); err == nil {
					stop()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		rt.recv.asks = []reportAsk{settle}
		rt.pass(stopped)
		if len(rt.refused) != 0 || rt.done[settle.ID] {
			t.Errorf("refused %v, done %v", rt.refused, rt.done)
		}
	})
	t.Run("out of time", func(t *testing.T) {
		rt, settle, accept := begin(t)
		old := askTimeout
		askTimeout = time.Second
		t.Cleanup(func() { askTimeout = old })
		rt.script("settle", "exec sleep 600")
		// A slow computer can use up the time before the command starts, and
		// then the ask comes again.
		for start := time.Now(); len(rt.calls()) == 0 && time.Since(start) < hangGuard; {
			rt.recv.asks = []reportAsk{settle, accept}
			rt.pass(ctx)
		}
		expect(t, rt, []string{settleCall}, refusal("ask-1", "It failed. The log of deck says why"))
	})
	t.Run("no settle command", func(t *testing.T) {
		rt, _, _ := begin(t)
		rt.deck.cfg.Commands.Settle = ""
		if threads := rt.current().Threads; threads[0].Mark != "" || threads[1].Mark == "" {
			t.Errorf("marks %q and %q", threads[0].Mark, threads[1].Mark)
		}
		rt.recv.asks = []reportAsk{{"ask-1", "settle", "main:fin", ""}}
		rt.pass(ctx)
		expect(t, rt, []string{}, nil)
	})
}

// Several reports come from the same facts, and still no two have the same time.
func TestReportTimesGoUp(t *testing.T) {
	rt := newReportTest(t)
	rt.set(fakeThread{id: "a", group: "user"})
	rt.read()
	ctx := context.Background()
	sent := func() []string {
		var times []string
		for _, r := range rt.recv.reports {
			times = append(times, r["madeAt"].(string))
		}
		rt.recv.reports = nil
		return times
	}
	rt.pass(ctx)
	rt.pass(ctx)
	// One that fails may have arrived all the same.
	rt.recv.status = http.StatusBadGateway
	rt.pass(ctx)
	rt.recv.status = 0
	rt.pass(ctx)
	want := []string{}
	for _, n := range []time.Duration{0, 1, 3} {
		want = append(want, testClock.Add(n*time.Microsecond).Format(time.RFC3339Nano))
	}
	if got := sent(); !slices.Equal(got, want) {
		t.Errorf("times %q, not %q", got, want)
	}

	// New facts have their own time.
	later := testClock.Add(time.Minute)
	rt.deck.now = func() time.Time { return later }
	rt.read()
	rt.pass(ctx)
	if got := sent(); !slices.Equal(got, []string{later.Format(time.RFC3339Nano)}) {
		t.Errorf("time %q, not that of the new facts", got)
	}
}

// Only the wall clock is sent, so only that may count when the clock is set back.
func TestReportTimeIsTheWallClock(t *testing.T) {
	var r reporter
	rep := threadReport{MadeAt: time.Now()}
	r.laterThanLast(&rep)
	for name, at := range map[string]time.Time{"sent": rep.MadeAt, "kept": r.sentAt} {
		if at != at.Round(0) {
			t.Errorf("the time %s has a monotonic reading: %v", name, at)
		}
	}
}

// The loop runs beside the others and stops with them.
func TestReportLoop(t *testing.T) {
	rt := newReportTest(t)
	rt.set(fakeThread{id: "a", group: "user"})
	rt.read()
	old := reportInterval
	reportInterval = time.Millisecond
	t.Cleanup(func() { reportInterval = old })
	got := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	rt.deck.cfg.Report.URL = srv.URL
	ctx, stop := context.WithCancel(context.Background())
	rt.deck.run(ctx)
	for range 2 {
		select {
		case <-got:
		case <-time.After(hangGuard):
			t.Error("no report")
		}
	}
	stop()
	if !rt.deck.wait(hangGuard) {
		t.Error("it did not stop")
	}
}

func TestReportConfig(t *testing.T) {
	base := `publicOrigin = "https://deck.example.com"
[[threads.instance]]
name = "main"
db = "/db"
webURL = "https://t3.example.com"
[[threads.instance]]
name = "plain"
db = "/db"
webURL = "http://t3.example.com"
[report]
`
	good := `url = "https://collect.example.com/v1/report"
tokenFile = "/run/token"
instances = ["main"]
`
	load := func(text string) (Config, error) {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(p)
	}
	cfg, err := load(base + good)
	if err != nil || cfg.Report.ValidMinutes != 15 || cfg.Commands.Settle != "" {
		t.Errorf("%+v, %v", cfg.Report, err)
	}
	if _, err := load(strings.TrimSuffix(base, "[report]\n") + "[consent]\nspoolDir = \"/run/consent\"\n"); err == nil || !strings.Contains(err.Error(), "needs [report]") {
		t.Errorf("threads without the section: %v", err)
	}
	if _, err := load(base + strings.Replace(good, "https://collect.example.com", "http://127.0.0.1:8081", 1)); err != nil {
		t.Errorf("this host over http: %v", err)
	}
	for _, c := range []struct{ name, text, says string }{
		{"no address", strings.Replace(good, "https://collect.example.com/v1/report", "", 1), "report.url"},
		{"plain http", strings.Replace(good, "https:", "http:", 1), "report.url"},
		{"a password", strings.Replace(good, "https://", "https://me:hunter2@", 1), "report.url"},
		{"a query", strings.Replace(good, "/v1/report", "/v1/report?a=1", 1), "report.url"},
		{"no token file", strings.Replace(good, "/run/token", "", 1), "tokenFile"},
		{"a relative token file", strings.Replace(good, "/run/token", "token", 1), "tokenFile"},
		{"no instances", strings.Replace(good, `"main"`, "", 1), "report.instances"},
		{"an unknown instance", strings.Replace(good, `"main"`, `"mian"`, 1), "mian"},
		{"one twice", strings.Replace(good, `"main"`, `"main", "main"`, 1), "twice"},
		{"links over http", strings.Replace(good, `"main"`, `"plain"`, 1), "webURL"},
		{"too long", good + "validMinutes = 11521\n", "validMinutes"},
		{"below zero", good + "validMinutes = -1\n", "validMinutes"},
		{"an unknown key", good + "tokn = 1\n", "unknown keys"},
	} {
		_, err := load(base + c.text)
		if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if _, err := load("publicOrigin = \"https://deck.example.com\"\n[report]\n" + good); err == nil || !strings.Contains(err.Error(), "not a threads.instance") {
		t.Errorf("without instances: %v", err)
	}
}
