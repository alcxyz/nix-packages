package main

import (
	"encoding/json"
	"net/url"
	"path"
	"strconv"
	"time"
)

// RowView is a thread as its report needs it.
type RowView struct {
	Title         string
	Project       string
	Link          string
	HasProgress   bool
	Progress      int
	NextAction    string
	ActionKind    string
	Goal          string
	Done          []string
	Remaining     []string
	Blocker       string
	VerdictReason string
	SettleLine    string
	LeftForYou    []string
	StallReasons  []string
	WaitingOn     []WaitingOn
	PRs           []PR
	// UnwatchedChecks are open PRs whose checks run while the thread has
	// stopped with no PR watch armed.
	UnwatchedChecks []string
	UpdatedAt       string
	SettledAt       string
	CanAccept       bool
	SummaryStale    bool
	// SummaryUnchecked marks a summary of a thread that changed after its
	// messages were last checked.
	SummaryUnchecked bool
}

// threadLink builds the T3 web app link of a thread, each path segment
// escaped.
func threadLink(in InstanceConfig, env, threadID string) string {
	if env == "" {
		return in.WebURL + "/"
	}
	return in.WebURL + "/" + url.PathEscape(env) + "/" + url.PathEscape(threadID)
}

// prNumber is a PR's number: from the status facts when they list the URL,
// otherwise the URL's last path segment when that is a number.
func prNumber(prURL string, prs []StatusPR) string {
	for _, pr := range prs {
		if pr.URL == prURL && pr.Number > 0 {
			return strconv.Itoa(pr.Number)
		}
	}
	u, err := url.Parse(prURL)
	if err != nil {
		return ""
	}
	n := path.Base(u.Path)
	if _, err := strconv.Atoi(n); err != nil {
		return ""
	}
	return n
}

// leftForYouList reads the Left-for-you steps, a list of strings or one
// string.
func leftForYouList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil && one != "" {
		return []string{one}
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// rowLocked builds a row. shown holds the cache entries whose text the
// grouping carries, so the row's staleness describes that text.
func (d *Deck) rowLocked(in InstanceConfig, env string, gr GroupRow, st StatusThread, shown map[string]CacheEntry) RowView {
	r := RowView{
		Title:         gr.Title,
		Project:       gr.Project,
		Link:          threadLink(in, env, gr.ThreadID),
		NextAction:    gr.NextAction,
		ActionKind:    gr.ActionKind,
		Goal:          gr.Goal,
		Done:          gr.Done,
		Remaining:     gr.Remaining,
		Blocker:       deref(gr.Blocker),
		VerdictReason: deref(gr.VerdictReason),
		StallReasons:  gr.Facts.StallReasons,
		WaitingOn:     gr.WaitingOn,
		UpdatedAt:     gr.UpdatedAt,
		SettledAt:     gr.SettledAt,
	}
	if gr.ProgressPct != nil {
		r.HasProgress = true
		r.Progress = *gr.ProgressPct
	}
	settle := gr.Facts.Settle
	if settle == nil {
		settle = st.Settle
	}
	if settle != nil {
		r.SettleLine = settle.Line
		r.LeftForYou = leftForYouList(settle.LeftForYou)
	}
	if len(r.StallReasons) == 0 {
		r.StallReasons = st.StallReasons
	}
	for _, pr := range gr.PRs {
		if isOpenPR(pr.State) {
			r.PRs = append(r.PRs, pr)
		}
	}
	for _, u := range gr.UnwatchedChecks {
		if u != "" {
			r.UnwatchedChecks = append(r.UnwatchedChecks, u)
		}
	}
	r.CanAccept = gr.Group == "settled-open" && !gr.Acknowledged && settledAtRE.MatchString(gr.SettledAt)

	key := cacheKey(in.Name, gr.ThreadID)
	p, probed := d.probes[key]
	current := basisOf(p.revision, gr.InventoryThread)
	if e, ok := shown[key]; ok && e.Summary != nil {
		if probed && p.revision != "" && e.Basis != current {
			r.SummaryStale = true
		}
		// A summary of another settlement is stale even without a probe:
		// settled threads the facts call done, or accepted ones, are not
		// probed.
		if e.Basis.Bucket != gr.Bucket || e.Basis.SettledAt != gr.SettledAt {
			r.SummaryStale = true
		}
		// The inventory moved past the last good check of a thread deck
		// still summarises, and no later check has caught up (yet, or
		// because it failed): the summary may be out of date.
		checked := e.ThreadUpdatedAt
		if probed {
			checked = p.updatedAt
		}
		if !r.SummaryStale && needsSummaryByFacts(gr.InventoryThread, st) && newerTime(gr.UpdatedAt, checked) {
			r.SummaryUnchecked = true
		}
	}
	return r
}

// newerTime reports whether RFC 3339 time a is after b. An unreadable time
// is never newer or older.
func newerTime(a, b string) bool {
	ta, err := time.Parse(time.RFC3339, a)
	if err != nil {
		return false
	}
	tb, err := time.Parse(time.RFC3339, b)
	if err != nil {
		return false
	}
	return ta.After(tb)
}
