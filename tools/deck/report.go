package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// With [report] configured, deck sends what it knows of the listed
// instances' threads to another service, and does the two things that
// service may ask for in return: settle a thread, or accept a settled one as
// done (ADR-0020). The README describes both directions.

// reportInterval is the time between reports. What the owner asks for comes
// with the answer to one, so it is also about how long they wait. Before
// there are facts to send, deck looks for them every reportStart.
var (
	reportInterval = 30 * time.Second
	reportStart    = time.Second
)

// askTimeout bounds all that is done for the asks of one answer.
var askTimeout = 2 * time.Minute

const (
	reportTimeout     = 30 * time.Second
	reportAnswerLimit = 1 << 20
	reportLockWait    = 15 * time.Second

	// The receiver refuses a report over these limits.
	reportMaxThreads = 500
	reportMaxItems   = 200
	reportMaxTitle   = 200
	reportMaxWhy     = 300
	reportMaxAsk     = 1000
	reportMaxArea    = 80
	reportMaxFact    = 200
	reportMaxPRs     = 3
)

var (
	reportIDRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,119}$`)
	reportTokenRE = regexp.MustCompile(`^[!-~]+$`)
)

// The states of a reported thread.
const (
	stateWaiting = "waiting"
	stateStalled = "stalled"
	stateSettle  = "settle"
	stateSettled = "settled"
	stateRunning = "running"
)

// reportOrder is the order of the threads in a report. One that is too long
// loses its last ones.
var reportOrder = []string{stateWaiting, stateStalled, stateSettle, stateSettled, stateRunning}

type threadReport struct {
	Version      int              `json:"version"`
	MadeAt       time.Time        `json:"madeAt"`
	ValidMinutes int              `json:"validMinutes"`
	Items        []reportItem     `json:"items"`
	Threads      []reportedThread `json:"threads"`
	Refused      []reportRefusal  `json:"refused,omitempty"`

	// leftOut counts the threads over the limit.
	leftOut int
}

// reportItem is something for the owner's list of what is going on.
type reportItem struct {
	ID string `json:"id"`
	// Cause is why the item is there: one the owner dismissed comes back
	// when it changes.
	Cause  string    `json:"cause"`
	From   string    `json:"from"`
	Title  string    `json:"title"`
	Why    string    `json:"why"`
	Needs  bool      `json:"needs"`
	Since  time.Time `json:"since"`
	Action string    `json:"action"`
	Link   string    `json:"link,omitempty"`
	Thread string    `json:"thread,omitempty"`
}

type reportedThread struct {
	ID    string      `json:"id"`
	State string      `json:"state"`
	Title string      `json:"title"`
	Area  string      `json:"area,omitempty"`
	Since time.Time   `json:"since"`
	Ask   string      `json:"ask,omitempty"`
	Facts [][2]string `json:"facts,omitempty"`
	Link  string      `json:"link"`
	// Mark stands for the thread as this report has it. An ask repeats it,
	// so deck can tell whether the owner saw the thread as it is now.
	Mark string `json:"mark,omitempty"`
}

type reportAsk struct {
	ID     string `json:"id"`
	Do     string `json:"do"`
	Thread string `json:"thread"`
	Mark   string `json:"mark"`
}

type reportRefusal struct {
	Ask string `json:"ask"`
	Why string `json:"why"`
}

// reportTarget is the thread behind a reported ID.
type reportTarget struct {
	in        InstanceConfig
	threadID  string
	settledAt string
	state     string
	mark      string
}

var errNoFacts = errors.New("not every reported instance has facts yet")

// reportState maps the grouping to a reported state; "" leaves the thread
// out. An unknown group is an error: guessing could hide a thread.
func reportState(group string) (string, error) {
	switch group {
	case "user":
		return stateWaiting, nil
	case "stalled":
		return stateStalled, nil
	case "agent", "waiting":
		return stateRunning, nil
	case "settle":
		return stateSettle, nil
	case "settled-open":
		return stateSettled, nil
	case "settled-done":
		return "", nil
	}
	return "", fmt.Errorf("the group command put a thread in the unknown group %q", group)
}

// threadReport builds the report from the facts in memory. Its time is when
// the oldest of them were read, so facts that stop refreshing grow old at the
// receiver instead of looking current.
func (d *Deck) threadReport(cfg ReportConfig) (threadReport, map[string]reportTarget, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	rep := threadReport{Version: 1, ValidMinutes: cfg.ValidMinutes, Items: []reportItem{}, Threads: []reportedThread{}}
	targets := map[string]reportTarget{}
	items := map[string]reportItem{}
	for _, name := range cfg.Instances {
		in, _ := d.cfg.instance(name)
		f := d.facts[name]
		if f.grouped == nil {
			return threadReport{}, nil, errNoFacts
		}
		if rep.MadeAt.IsZero() || f.readAt.Before(rep.MadeAt) {
			rep.MadeAt = f.readAt
		}
		env := d.environmentID(in, f.inventory)
		// The grouping drops when a thread was made and until when it is
		// snoozed.
		inv := map[string]InventoryThread{}
		for _, t := range f.inventory.Threads {
			inv[t.ThreadID] = t
		}
		for _, sec := range f.grouped.Sections {
			for _, gr := range sec.Threads {
				state, err := reportState(gr.Group)
				if err != nil {
					return threadReport{}, nil, err
				}
				if state == "" {
					continue
				}
				st := f.status[gr.ThreadID]
				row := d.rowLocked(in, env, gr, st, f.summaries)
				t := reportedThread{
					ID:    reportID(name+":", gr.ThreadID),
					State: state,
					Title: oneLine(row.Title, reportMaxTitle),
					Area:  oneLine(row.Project, reportMaxArea),
					Since: reportSince(state, row, st, inv[gr.ThreadID].CreatedAt, f.readAt),
					Ask:   oneLine(reportText(state, row), reportMaxAsk),
					Link:  row.Link,
				}
				if t.Title == "" {
					t.Title = oneLine(gr.ThreadID, reportMaxTitle)
				}
				label := ""
				if len(cfg.Instances) > 1 {
					label = in.Label
				}
				t.Facts = reportFacts(label, state, row, st)
				switch {
				case state == stateSettled && row.CanAccept:
					t.Mark = reportID("", row.SettledAt)
				case state == stateSettle && d.cfg.Commands.Settle != "":
					t.Mark = settleMark(row, st)
				}
				if _, twice := targets[t.ID]; twice {
					continue
				}
				targets[t.ID] = reportTarget{in: in, threadID: gr.ThreadID, settledAt: row.SettledAt, state: state, mark: t.Mark}
				rep.Threads = append(rep.Threads, t)
				until, err := time.Parse(time.RFC3339, inv[gr.ThreadID].SnoozedUntil)
				if snoozed := err == nil && until.After(d.now()); state == stateWaiting && !snoozed {
					items[t.ID] = waitingItem(t, row, st)
				}
			}
		}
	}

	rank := map[string]int{}
	for i, s := range reportOrder {
		rank[s] = i
	}
	sort.SliceStable(rep.Threads, func(i, j int) bool {
		return rank[rep.Threads[i].State] < rank[rep.Threads[j].State]
	})
	if n := len(rep.Threads); n > reportMaxThreads {
		rep.leftOut = n - reportMaxThreads
		rep.Threads = rep.Threads[:reportMaxThreads]
	}
	byState := map[string][]reportedThread{}
	for _, t := range rep.Threads {
		byState[t.State] = append(byState[t.State], t)
	}
	for _, g := range []struct{ state, one, many string }{
		{stateStalled, "1 stalled thread", "%d stalled threads"},
		{stateSettle, "1 finished thread to settle", "%d finished threads to settle"},
		{stateSettled, "1 settled thread that may not be done", "%d settled threads that may not be done"},
	} {
		if list := byState[g.state]; len(list) > 0 {
			title := g.one
			if len(list) > 1 {
				title = fmt.Sprintf(g.many, len(list))
			}
			rep.Items = append(rep.Items, groupItem(g.state, title, list))
		}
	}
	for _, t := range byState[stateWaiting] {
		if it, ok := items[t.ID]; ok && len(rep.Items) < reportMaxItems {
			rep.Items = append(rep.Items, it)
		}
	}
	return rep, targets, nil
}

// waitingItem is a waiting thread as something the owner has to act on. Its
// cause is when the thread stopped, so a dismissed one comes back with the
// next question.
func waitingItem(t reportedThread, row RowView, st StatusThread) reportItem {
	action := "Open"
	switch row.ActionKind {
	case "decide":
		action = "Answer"
	case "deploy":
		action = "Deploy"
	case "review":
		action = "Review"
	case "unblock":
		action = "Unblock"
	}
	return reportItem{
		ID: reportID("thread-", t.ID), Cause: reportID("since-", first(st.IdleSince, row.UpdatedAt, t.ID)),
		From: "Thread", Title: t.Title, Why: noStop(oneLine(t.Ask, reportMaxWhy)), Needs: true,
		Since: t.Since, Action: action, Thread: t.ID,
	}
}

// groupItem stands for threads that can wait. Its cause is their newest
// time, until the reporter has seen the group before (see groupCauses).
func groupItem(state, title string, list []reportedThread) reportItem {
	oldest, newest := list[0].Since, list[0].Since
	var names []string
	for _, t := range list {
		if t.Since.Before(oldest) {
			oldest = t.Since
		}
		if t.Since.After(newest) {
			newest = t.Since
		}
		names = append(names, t.Title)
	}
	return reportItem{
		ID: state, Cause: newest.UTC().Format(time.RFC3339Nano), From: "Threads", Title: title,
		Why:   noStop(oneLine(strings.Join(names, "; "), reportMaxWhy)),
		Since: oldest, Action: "Look", Link: "/threads",
	}
}

// reportText says where the thread stands, for its state.
func reportText(state string, row RowView) string {
	left := strings.Join(row.LeftForYou, "; ")
	var waits []string
	for _, w := range row.WaitingOn {
		if w.Description != "" {
			waits = append(waits, w.Description)
		}
	}
	waitsFor := strings.Join(waits, "; ")
	switch state {
	case stateWaiting:
		return first(row.NextAction, left, waitsFor, "It waits for you, but does not say what for")
	case stateStalled:
		text := "It stopped with work left"
		if len(row.StallReasons) > 0 {
			text += ": " + strings.Join(row.StallReasons, ", ")
		}
		if row.NextAction != "" {
			text += ". Next: " + row.NextAction
		}
		return text
	case stateSettle:
		return first(strings.Join(row.Done, "; "), row.SettleLine)
	case stateSettled:
		if left != "" {
			return "Left for you: " + left
		}
		return first(row.VerdictReason, row.SettleLine)
	}
	return first(waitsFor, row.NextAction)
}

// reportFacts are the figures beside a thread, at most eleven.
func reportFacts(label, state string, row RowView, st StatusThread) [][2]string {
	var facts [][2]string
	add := func(name, value string) {
		if v := oneLine(value, reportMaxFact); v != "" {
			facts = append(facts, [2]string{name, v})
		}
	}
	add("T3 Code", label)
	add("Goal", row.Goal)
	if row.HasProgress {
		add("Progress", fmt.Sprintf("%d %%", row.Progress))
	}
	if state != stateSettle { // its text says this already
		add("Done", strings.Join(row.Done, "; "))
	}
	add("Left", strings.Join(row.Remaining, "; "))
	add("Blocked by", row.Blocker)
	for i, pr := range row.PRs {
		if i == reportMaxPRs {
			break
		}
		if n := prNumber(pr.URL, st.PRs); n != "" {
			add("Pull request", "#"+n+", open")
		} else {
			add("Pull request", pr.URL)
		}
	}
	if len(row.UnwatchedChecks) > 0 {
		add("Checks", "Still running, and nothing watches them")
	}
	switch {
	case row.SummaryStale:
		add("Summary", "Older than the latest messages")
	case row.SummaryUnchecked:
		add("Summary", "May be older than the latest messages")
	}
	return facts
}

// reportSince is when the thread came into its state, as near as the facts
// tell.
func reportSince(state string, row RowView, st StatusThread, createdAt string, readAt time.Time) time.Time {
	times := []string{st.IdleSince, row.UpdatedAt, createdAt}
	switch state {
	case stateSettled:
		times = []string{row.SettledAt, row.UpdatedAt, createdAt}
	case stateRunning:
		times = []string{st.LastUserAt, createdAt, row.UpdatedAt}
	}
	for _, s := range times {
		if at, err := time.Parse(time.RFC3339, s); err == nil && !at.IsZero() {
			return at
		}
	}
	return readAt
}

// settleMark changes when the thread has run again, got a message or got
// another open pull request. T3's updatedAt also moves for less than that,
// which would drop what the owner asked for without a reason they could see.
func settleMark(row RowView, st StatusThread) string {
	parts := []string{first(st.IdleSince, row.UpdatedAt), st.LastUserAt}
	for _, pr := range row.PRs {
		parts = append(parts, pr.URL)
	}
	return digest(strings.Join(parts, "\n"))
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// reportID gives an ID the receiver takes: the prefix and s, or a digest of s
// where s does not fit.
func reportID(prefix, s string) string {
	if id := prefix + s; reportIDRE.MatchString(id) {
		return id
	}
	return prefix + digest(s)
}

func first(texts ...string) string {
	for _, s := range texts {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// oneLine puts s on one line of at most limit characters.
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:limit-1])) + "…"
}

// noStop drops the full stop at the end, since the receiver may add to s.
func noStop(s string) string {
	return first(strings.TrimRight(s, ". "), s)
}

// reporter sends the reports and does what comes back. One goroutine owns it.
type reporter struct {
	deck   *Deck
	cfg    ReportConfig
	client *http.Client
	log    *slog.Logger
	// refused goes with the next report that arrives.
	refused []reportRefusal
	// done holds the asks deck has done and still gets.
	done map[string]bool
	// sentAt is the time in the last report that was sent.
	sentAt time.Time
	// groups is what the last report had for each group item.
	groups map[string]groupSeen
	// problem is the last failure to report, and leftOut how many threads
	// did not fit, each logged once.
	problem string
	leftOut int
}

func newReporter(d *Deck) *reporter {
	return &reporter{
		deck:   d,
		cfg:    *d.cfg.Report,
		log:    d.log,
		done:   map[string]bool{},
		groups: map[string]groupSeen{},
		client: &http.Client{
			Timeout: reportTimeout,
			// A redirect would take the token along.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (r *reporter) loop(ctx context.Context) {
	for {
		wait := reportInterval
		if !r.pass(ctx) {
			wait = reportStart
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// pass sends one report. When something was asked for, it sends another with
// how that went. It gives false while there are no facts to send.
func (r *reporter) pass(ctx context.Context) bool {
	rep, targets, err := r.deck.threadReport(r.cfg)
	if errors.Is(err, errNoFacts) {
		return false
	}
	if asks := r.report(ctx, rep, err); len(asks) > 0 && r.handle(ctx, asks, targets) {
		rep, _, err = r.deck.threadReport(r.cfg)
		r.report(ctx, rep, err)
	}
	return true
}

// groupSeen is a group item as deck last sent it.
type groupSeen struct {
	threads map[string]time.Time // when each came into its state
	cause   string
}

// groupCauses gives each group item its cause: a new one when a thread joined
// the group or stopped again, and the same one when a thread only left. So an item the owner
// dismissed comes back for something new, not because they settled a thread.
// deck forgets this when it restarts, and a dismissed item may come back then.
func (r *reporter) groupCauses(rep *threadReport) {
	for _, state := range []string{stateStalled, stateSettle, stateSettled} {
		now := groupSeen{threads: map[string]time.Time{}}
		last, known := r.groups[state]
		joined := false
		for _, t := range rep.Threads {
			if t.State == state {
				now.threads[t.ID] = t.Since
				since, there := last.threads[t.ID]
				joined = joined || !there || t.Since.After(since)
			}
		}
		for i := range rep.Items {
			it := &rep.Items[i]
			if it.ID != state {
				continue
			}
			switch {
			case known && joined:
				it.Cause = "joined-" + r.deck.now().UTC().Format(time.RFC3339Nano)
			case known:
				it.Cause = last.cause
			}
			now.cause = it.Cause
		}
		r.groups[state] = now
	}
}

// laterThanLast gives every report a later time than the one before it. Several
// are made from the same facts, and the receiver refuses another one of the same
// time, since it cannot tell which is newer. Each step is too small to make old
// facts look current.
func (r *reporter) laterThanLast(rep *threadReport) {
	// The receiver gets the wall clock alone. With its monotonic reading, After
	// would not see that the clock was set back.
	rep.MadeAt = rep.MadeAt.Round(0)
	if !rep.MadeAt.After(r.sentAt) {
		rep.MadeAt = r.sentAt.Add(time.Microsecond)
	}
	r.sentAt = rep.MadeAt
}

// report sends rep, unless err says it could not be made, and gives what was
// asked for in return.
func (r *reporter) report(ctx context.Context, rep threadReport, err error) []reportAsk {
	if rep.leftOut != r.leftOut {
		r.leftOut = rep.leftOut
		r.log.Warn("threads left out of the report, over its limit", "threads", rep.leftOut)
	}
	var asks []reportAsk
	if err == nil {
		rep.Refused = r.refused
		r.groupCauses(&rep)
		r.laterThanLast(&rep)
		asks, err = r.send(ctx, rep)
	}
	switch {
	case ctx.Err() != nil:
		return nil
	case err != nil:
		if r.problem != err.Error() {
			r.log.Warn("report failed", "err", err.Error())
		}
		r.problem = err.Error()
		return nil
	case r.problem != "":
		r.log.Info("report arrived again")
		r.problem = ""
	}
	r.refused = nil
	return asks
}

func (r *reporter) send(ctx context.Context, rep threadReport) ([]reportAsk, error) {
	// Read each time, so a new token needs no restart.
	raw, err := os.ReadFile(r.cfg.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if !reportTokenRE.MatchString(token) {
		return nil, errors.New("the token file does not hold one token")
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rep); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.cfg.URL, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, reportAnswerLimit))
	if err != nil {
		return nil, fmt.Errorf("read the answer: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
		var a struct {
			Asks []reportAsk `json:"asks"`
		}
		if err := json.Unmarshal(answer, &a); err != nil {
			return nil, errors.New("the answer is not the expected JSON")
		}
		return a.Asks, nil
	}
	return nil, fmt.Errorf("the receiver answered %d%s", resp.StatusCode, stderrHint(answer))
}

// handle does what was asked of threads that still are as the owner saw
// them, and reports whether there is news to send. It leaves the others
// alone: the next report shows how they are now, and the ask goes with it.
func (r *reporter) handle(service context.Context, asks []reportAsk, sent map[string]reportTarget) bool {
	d := r.deck
	ctx, cancel := context.WithTimeout(service, askTimeout)
	defer cancel()

	// The facts in memory may be a minute old, so read them again first.
	read := map[string]bool{}
	for _, a := range asks {
		t, ok := sent[a.Thread]
		if _, tried := read[t.in.Name]; !ok || tried {
			continue
		}
		read[t.in.Name] = r.refresh(ctx, t.in)
	}
	_, now, err := d.threadReport(r.cfg)
	if err != nil {
		return false
	}

	done := map[string]bool{}
	acted := map[string]InstanceConfig{}
	news := false
	for _, a := range asks {
		t, ok := now[a.Thread]
		if !ok || !read[t.in.Name] || ctx.Err() != nil {
			// Without fresh facts or time left deck does nothing. The ask
			// comes again.
			done[a.ID] = r.done[a.ID]
			continue
		}
		news = true
		if t.mark == "" || t.mark != a.Mark {
			continue
		}
		why := "It was done, but the thread still looks the same"
		if !r.done[a.ID] {
			why = r.do(ctx, a, t)
		}
		switch {
		case service.Err() != nil:
			// deck stops. The thread is read again before the next try.
			return false
		case why != "":
			r.refused = append(r.refused, reportRefusal{Ask: a.ID, Why: oneLine(why, reportMaxWhy)})
		default:
			done[a.ID] = true
			acted[t.in.Name] = t.in
		}
	}
	r.done = done
	// The time for the asks may be over, but the news should be right.
	for _, in := range acted {
		r.refresh(service, in)
	}
	return news
}

// do does one ask, and says why when it did not.
func (r *reporter) do(ctx context.Context, a reportAsk, t reportTarget) string {
	var err error
	switch {
	case a.Do == "settle" && t.state == stateSettle:
		err = r.deck.cmds.settle(ctx, t.in, t.threadID)
	case a.Do == "accept" && t.state == stateSettled:
		var args []string
		if args, err = ackArgs([]string{t.threadID}, []string{t.settledAt}); err == nil {
			err = r.deck.cmds.ack(ctx, args)
		}
	default:
		return "This cannot be done to the thread as it is now"
	}
	log := r.log.With("do", a.Do, "instance", t.in.Name, "thread", t.threadID)
	if err == nil {
		log.Info("did what the owner asked for")
		return ""
	}
	log.Warn("what the owner asked for failed", "err", err.Error())
	var failed *commandError
	if errors.As(err, &failed) && failed.hint != "" {
		return "It failed" + failed.hint
	}
	return "It failed. The log of deck says why"
}

// refresh reads an instance's facts again and says whether that worked.
func (r *reporter) refresh(ctx context.Context, in InstanceConfig) bool {
	err := r.deck.refreshFacts(ctx, in, reportLockWait)
	switch {
	case errors.Is(err, errRefreshBusy):
		return false
	case err != nil:
		r.deck.factsError(in.Name, err)
		return false
	}
	r.deck.schedule()
	return true
}
