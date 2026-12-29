package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: devlog <daily|weekly|catch-up> [flags]")
		os.Exit(1)
	}

	switch os.Args[1] {
	case "daily":
		os.Exit(runDaily(os.Args[2:]))
	case "weekly":
		os.Exit(runWeekly(os.Args[2:]))
	case "catch-up":
		os.Exit(runCatchUp(os.Args[2:]))
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\nusage: devlog <daily|weekly|catch-up> [flags]\n", os.Args[1])
		os.Exit(1)
	}
}

// --- daily ---

func runDaily(args []string) int {
	fs := flag.NewFlagSet("daily", flag.ExitOnError)
	repoPath := fs.String("repo", "", "Path to the journal git repo (required)")
	dateStr := fs.String("date", lastCompleteDevlogDate().Format("2006-01-02"), "Devlog date to generate (YYYY-MM-DD). Covers 05:00 that day through 04:59 the next day.")
	ghUser := fs.String("user", "alcxyz", "GitHub username for activity lookup")
	forgejoURL := fs.String("forgejo-url", "", "Forgejo base URL for activity lookup; the token is read from FORGEJO_API_TOKEN_FILE. Empty disables Forgejo.")
	forgejoUser := fs.String("forgejo-user", "alcxyz", forgejoUserUsage)
	ghApp := fs.String("github-app", "", githubAppUsage)
	fs.Parse(args)

	src, err := newSources(*ghUser, *ghApp, *forgejoURL, *forgejoUser)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	if err := gitSync(*repoPath); err != nil {
		fmt.Fprintf(os.Stderr, "error syncing journal: %v\n", err)
		return 1
	}

	date, err := time.Parse("2006-01-02", *dateStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid date: %s\n", *dateStr)
		return 1
	}

	generated, err := generateDaily(*repoPath, date, src)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if !generated {
		return 0
	}

	ds := date.Format("2006-01-02")
	if err := gitCommitAndPush(*repoPath, filepath.Join("devlog", ds+".md"), "devlog: "+ds); err != nil {
		fmt.Fprintf(os.Stderr, "error committing: %v\n", err)
		return 1
	}

	fmt.Printf("Done: %s\n", filepath.Join(*repoPath, "devlog", ds+".md"))
	return 0
}

const (
	forgejoUserUsage = "Comma-separated Forgejo usernames whose activity counts, such as the user and their agent accounts. The token must be able to read their private activity."
	githubAppUsage   = "GitHub App acting for the user, such as an agent identity; its pull requests and issues count as the user's. Empty disables."
)

// activitySources are the forges devlog reads; forgejo is nil when disabled.
// ghApp, when set, is a GitHub App whose pull requests and issues count as
// the user's. Its commits keep the user's identity, so commit search needs no
// App query.
type activitySources struct {
	ghUser  string
	ghApp   string
	forgejo *forgejoClient
}

func newSources(ghUser, ghApp, forgejoURL, forgejoUsers string) (activitySources, error) {
	src := activitySources{ghUser: ghUser, ghApp: ghApp}
	if forgejoURL == "" {
		return src, nil
	}
	client, err := newForgejoClient(forgejoURL, splitUsers(forgejoUsers))
	if err != nil {
		return src, err
	}
	src.forgejo = client
	return src, nil
}

// splitUsers parses a comma-separated user list, dropping blanks and
// repeats.
func splitUsers(list string) []string {
	var users []string
	seen := map[string]bool{}
	for _, u := range strings.Split(list, ",") {
		u = strings.TrimSpace(u)
		if u == "" || seen[strings.ToLower(u)] {
			continue
		}
		seen[strings.ToLower(u)] = true
		users = append(users, u)
	}
	return users
}

// commitRef is one commit and the forge its diff is fetched from.
type commitRef struct {
	Source  string
	Repo    string
	SHA     string
	Message string
}

func generateDaily(repoPath string, date time.Time, src activitySources) (bool, error) {
	ds := date.Format("2006-01-02")
	start, end := devlogWindow(date)
	window := formatWindow(start, end)
	outfile := filepath.Join(repoPath, "devlog", ds+".md")
	if fileExists(outfile) {
		fmt.Printf("Devlog for %s already exists: %s\n", ds, outfile)
		return false, nil
	}

	fmt.Printf("Generating devlog for %s (%s)...\n", ds, window)

	// Forgejo errors fail the run: an entry written without it would be
	// incomplete and never regenerated.
	var commits []commitRef
	var prs, issues string
	if src.forgejo != nil {
		events, err := src.forgejo.fetchEvents(start, end)
		if err != nil {
			return false, fmt.Errorf("error fetching Forgejo activity for %s: %w", ds, err)
		}
		commits, prs, issues, err = summarizeForgejoEvents(events, src.forgejo.fetchPushCommits)
		if err != nil {
			return false, fmt.Errorf("error reading Forgejo activity for %s: %w", ds, err)
		}
	}

	ghCommits, err := fetchCommitData(src.ghUser, date)
	if err != nil {
		return false, fmt.Errorf("error fetching commits for %s: %w", ds, err)
	}
	// GitHub mirrors of Forgejo repositories carry the same commits.
	commits = withoutReported(mergeCommits(commits, ghCommits), reportedCommits(repoPath, date))

	ghPRs, err := src.fetchGitHubItems(date, "pr")
	if err != nil {
		return false, fmt.Errorf("fetch GitHub PR activity: %w", err)
	}
	ghIssues, err := src.fetchGitHubItems(date, "issue")
	if err != nil {
		return false, fmt.Errorf("fetch GitHub issue activity: %w", err)
	}
	prs = joinLines(prs, ghPRs)
	issues = joinLines(issues, ghIssues)

	if len(commits) == 0 && prs == "" && issues == "" {
		mustMkdir(filepath.Dir(outfile))
		content := fmt.Sprintf("---\ndate: %s\nwindow: %s\n---\n# Devlog — %s\n\nNo activity.\n", ds, window, ds)
		if err := os.WriteFile(outfile, []byte(content), 0644); err != nil {
			return false, fmt.Errorf("error writing file: %w", err)
		}
		fmt.Printf("No activity for %s.\n", ds)
	} else {
		fmt.Println("Fetching diffs...")
		diffs, err := fetchDiffs(commits, src.forgejo)
		if err != nil {
			return false, fmt.Errorf("error fetching diffs for %s: %w", ds, err)
		}

		prompt := buildDailyPrompt(ds, window, diffs, prs, issues)
		mustMkdir(filepath.Dir(outfile))
		if err := runLLM(prompt, outfile); err != nil {
			return false, fmt.Errorf("error running LLM for %s: %w", ds, err)
		}
		if err := appendReported(outfile, commits); err != nil {
			return false, err
		}
	}

	return true, nil
}

// searchWaits are the pauses before each new attempt at a failed search.
var searchWaits = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

var errTooManyResults = errors.New("GitHub search has more than 1000 results")

// completeSearch retries a failed search from its first page: GitHub now and
// then answers with incomplete results and is whole again minutes later.
func completeSearch(kind, query string) (string, error) {
	out, err := searchOnce(kind, query)
	for _, wait := range searchWaits {
		if err == nil || errors.Is(err, errTooManyResults) {
			break
		}
		fmt.Fprintf(os.Stderr, "%v; trying again in %s\n", err, wait)
		time.Sleep(wait)
		out, err = searchOnce(kind, query)
	}
	return out, err
}

// GitHub search exposes at most 1000 results. Missing metadata, unstable
// totals, repeated pages and incomplete searches cannot establish a whole day.
func searchOnce(kind, query string) (string, error) {
	var all []json.RawMessage
	seen := map[string]bool{}
	total := -1
	for page := 1; page <= 10; page++ {
		out, err := run("gh", "api", fmt.Sprintf("search/%s?q=%s&per_page=100&page=%d", kind, query, page))
		if err != nil {
			return "", err
		}
		var result struct {
			Total      *int              `json:"total_count"`
			Incomplete *bool             `json:"incomplete_results"`
			Items      []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			return "", err
		}
		if result.Total == nil || result.Incomplete == nil || *result.Incomplete || *result.Total < 0 || result.Items == nil {
			return "", fmt.Errorf("incomplete GitHub %s search", kind)
		}
		if *result.Total > 1000 {
			return "", errTooManyResults
		}
		if total >= 0 && total != *result.Total {
			return "", fmt.Errorf("GitHub search changed during pagination")
		}
		total = *result.Total
		for _, item := range result.Items {
			var id struct {
				SHA string `json:"sha"`
				URL string `json:"url"`
			}
			if err := json.Unmarshal(item, &id); err != nil {
				return "", err
			}
			key := id.URL + id.SHA
			if key == "" || seen[key] {
				return "", fmt.Errorf("GitHub search has missing or repeated identities")
			}
			seen[key] = true
			all = append(all, item)
		}
		if len(all) == total {
			data, err := json.Marshal(struct {
				Items []json.RawMessage `json:"items"`
			}{all})
			return string(data), err
		}
		if len(all) > total || len(result.Items) == 0 {
			return "", fmt.Errorf("truncated GitHub search")
		}
	}
	return "", fmt.Errorf("GitHub search pagination limit reached")
}

func fetchCommitData(user string, date time.Time) ([]commitRef, error) {
	start, end := devlogWindow(date)
	query := fmt.Sprintf("author:%s+committer-date:%s..%s", user, start.Format("2006-01-02"), end.Format("2006-01-02"))
	out, err := completeSearch("commits", query)
	if err != nil {
		return nil, err
	}

	var result struct {
		Items []struct {
			SHA        string `json:"sha"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Commit struct {
				Message   string `json:"message"`
				Committer struct {
					Date time.Time `json:"date"`
				} `json:"committer"`
			} `json:"commit"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, err
	}

	var commits []commitRef
	for _, item := range result.Items {
		if !inDevlogWindow(item.Commit.Committer.Date, start, end) {
			continue
		}
		commits = append(commits, commitRef{
			Source:  "github",
			Repo:    item.Repository.FullName,
			SHA:     item.SHA,
			Message: strings.Split(item.Commit.Message, "\n")[0],
		})
	}
	return commits, nil
}

// mergeCommits appends commits whose SHA is not already present, keeping the
// first source seen for each.
func mergeCommits(lists ...[]commitRef) []commitRef {
	seen := make(map[string]bool)
	var merged []commitRef
	for _, list := range lists {
		for _, c := range list {
			if seen[c.SHA] {
				continue
			}
			seen[c.SHA] = true
			merged = append(merged, c)
		}
	}
	return merged
}

func joinLines(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "\n")
}

// fetchGitHubItems lists the user's pull requests or issues, and the GitHub
// App's when one is configured.
func (src activitySources) fetchGitHubItems(date time.Time, itemType string) (string, error) {
	lines, err := fetchSearchItems(src.ghUser, date, itemType)
	if err != nil || src.ghApp == "" {
		return lines, err
	}
	appLines, err := fetchSearchItems("app/"+src.ghApp, date, itemType)
	if err != nil {
		return "", err
	}
	return joinLines(lines, appLines), nil
}

func fetchSearchItems(user string, date time.Time, itemType string) (string, error) {
	start, end := devlogWindow(date)
	query := fmt.Sprintf("author:%s+type:%s+updated:%s..%s", user, itemType, start.Format("2006-01-02"), end.Format("2006-01-02"))
	out, err := completeSearch("issues", query)
	if err != nil {
		return "", err
	}

	var result struct {
		Items []struct {
			Number        int       `json:"number"`
			Title         string    `json:"title"`
			State         string    `json:"state"`
			RepositoryURL string    `json:"repository_url"`
			UpdatedAt     time.Time `json:"updated_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return "", err
	}

	var lines []string
	for _, item := range result.Items {
		if !inDevlogWindow(item.UpdatedAt, start, end) {
			continue
		}
		repo := item.RepositoryURL[strings.LastIndex(item.RepositoryURL, "/")+1:]
		lines = append(lines, fmt.Sprintf("- [%s] #%d %s (%s)", repo, item.Number, item.Title, item.State))
	}
	return strings.Join(lines, "\n"), nil
}

// Diffs are truncated per commit, and once the total budget is spent the
// remaining commits are listed by message only, to keep busy days within the
// model's context.
const (
	maxDiffLines      = 200
	maxTotalDiffLines = 4000
)

// A failed diff request from either configured source fails generation, except
// a Forgejo commit its still-readable repository has pruned, which is listed
// with its message and noted as having no diff.
func fetchDiffs(commits []commitRef, forgejo *forgejoClient) (string, error) {
	var diffs strings.Builder
	total := 0
	for _, c := range commits {
		if total >= maxTotalDiffLines {
			fmt.Fprintf(&diffs, "\n### %s — %s\n(diff omitted: daily diff budget reached)\n", c.Repo, c.Message)
			continue
		}
		var detail string
		var err error
		switch c.Source {
		case "forgejo":
			detail, err = forgejo.fetchDiff(c.Repo, c.SHA)
			if errors.Is(err, errCommitGone) {
				fmt.Fprintf(&diffs, "\n### %s — %s\n(diff unavailable: the commit was later rewritten or its branch deleted, and the repository no longer holds it)\n", c.Repo, c.Message)
				continue
			}
			if err != nil {
				return "", fmt.Errorf("diff %s@%s: %w", c.Repo, c.SHA, err)
			}
		default:
			jq := `"Files changed: \(.stats.total // 0) (+\(.stats.additions // 0) -\(.stats.deletions // 0))\n" + ([.files[] | "  \(.filename) (+\(.additions) -\(.deletions))"] | join("\n")) + "\n\nPatch (truncated):\n" + ([.files[] | select(.patch != null) | "--- \(.filename)\n\(.patch)"] | join("\n"))`
			detail, err = run("gh", "api", fmt.Sprintf("repos/%s/commits/%s", c.Repo, c.SHA), "--jq", jq)
		}
		if err != nil {
			return "", fmt.Errorf("diff %s@%s: %w", c.Repo, c.SHA, err)
		} else {
			limit := maxDiffLines
			if remaining := maxTotalDiffLines - total; remaining < limit {
				limit = remaining
			}
			lines := strings.Split(detail, "\n")
			if len(lines) > limit {
				lines = lines[:limit]
				detail = strings.Join(lines, "\n") + "\n(truncated)"
			}
			total += len(lines)
		}

		fmt.Fprintf(&diffs, "\n### %s — %s\n%s\n", c.Repo, c.Message, detail)
	}
	return diffs.String(), nil
}

func buildDailyPrompt(date, window, diffs, prs, issues string) string {
	if prs == "" {
		prs = "None"
	}
	if issues == "" {
		issues = "None"
	}

	return fmt.Sprintf(`You are writing a daily devlog entry. You have access to actual commit diffs — use them to understand what was really done, not just the commit messages (which may be vague or uninformative).

Output ONLY the raw markdown — no code fences, no commentary, no preamble.

Format:
---
date: %s
window: %s
---
# Devlog — %s

## What happened
(Narrative description of the day's work, organized by project/theme. Describe what was actually built, fixed, or changed based on the diffs. Be specific — mention file types, features, patterns. 1-2 paragraphs.)

## Changes by repo

### repo-name
- Bullet points describing each meaningful change (not just repeating commit messages — interpret the diffs)

(repeat for each repo)

## PRs
(list if any, omit section entirely if none)

## Issues
(list if any, omit section entirely if none)

Rules:
- Output starts with --- (the frontmatter delimiter), nothing before it
- The devlog date covers the local time window %s
- Analyze the diffs to understand what actually changed, don't just parrot commit messages
- Merge related commits into a single description when they're part of the same logical change
- Be specific about what code/features were added or modified
- Keep it concise but informative
- Refer to local files using repository-relative paths in inline code spans, or use forge URLs. Never link to local filesystem paths (including absolute paths, /tmp paths, or file:// URLs).

COMMIT DIFFS:
%s

PULL REQUESTS:
%s

ISSUES:
%s`, date, window, date, window, diffs, prs, issues)
}

// --- catch-up ---

func runCatchUp(args []string) int {
	fs := flag.NewFlagSet("catch-up", flag.ExitOnError)
	repoPath := fs.String("repo", "", "Path to the journal git repo (required)")
	endStr := fs.String("end", lastCompleteDevlogDate().Format("2006-01-02"), "Last devlog date to consider (YYYY-MM-DD). Dates cover 05:00 through 04:59 the next day.")
	startStr := fs.String("start", "", "First date to consider (YYYY-MM-DD). Defaults to -days before end")
	days := fs.Int("days", 30, "Number of recent days to scan when -start is not set")
	ghUser := fs.String("user", "alcxyz", "GitHub username for activity lookup")
	forgejoURL := fs.String("forgejo-url", "", "Forgejo base URL for activity lookup; the token is read from FORGEJO_API_TOKEN_FILE. Empty disables Forgejo.")
	forgejoUser := fs.String("forgejo-user", "alcxyz", forgejoUserUsage)
	ghApp := fs.String("github-app", "", githubAppUsage)
	refreshWeekly := fs.Bool("weekly", true, "Refresh complete weekly summaries affected by newly generated daily entries")
	fs.Parse(args)

	src, err := newSources(*ghUser, *ghApp, *forgejoURL, *forgejoUser)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	if err := gitSync(*repoPath); err != nil {
		fmt.Fprintf(os.Stderr, "error syncing journal: %v\n", err)
		return 1
	}

	end, err := time.Parse("2006-01-02", *endStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid end date: %s\n", *endStr)
		return 1
	}

	var start time.Time
	if *startStr != "" {
		start, err = time.Parse("2006-01-02", *startStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid start date: %s\n", *startStr)
			return 1
		}
	} else {
		if *days < 1 {
			fmt.Fprintln(os.Stderr, "-days must be at least 1")
			return 1
		}
		start = end.AddDate(0, 0, -*days+1)
	}
	if start.After(end) {
		fmt.Fprintf(os.Stderr, "start date %s is after end date %s\n", start.Format("2006-01-02"), end.Format("2006-01-02"))
		return 1
	}

	fmt.Printf("Scanning devlog from %s to %s...\n", start.Format("2006-01-02"), end.Format("2006-01-02"))

	var changed []string
	var generatedDates []time.Time
	affectedWeeks := make(map[string]time.Time)
	// A failure stops generation, but the entries already written are still
	// committed, since the next run skips them as existing. Weeklies missing
	// an existing daily entry are refreshed on every run, so a failed refresh
	// is retried.
	failed := false
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		generated, err := generateDaily(*repoPath, d, src)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			failed = true
			break
		}
		if generated {
			ds := d.Format("2006-01-02")
			generatedDates = append(generatedDates, d)
			changed = append(changed, filepath.Join("devlog", ds+".md"))
			monday := weekday(d, time.Monday)
			weekStr := isoWeekString(monday)
			affectedWeeks[weekStr] = monday
		}
	}

	if *refreshWeekly {
		for d := weekday(start, time.Monday); !d.After(end); d = d.AddDate(0, 0, 7) {
			if weeklyMissesDaily(*repoPath, d) {
				affectedWeeks[isoWeekString(d)] = d
			}
		}
		completeThrough := lastCompleteDevlogDate()
		for weekStr, monday := range affectedWeeks {
			if !weekIsComplete(monday, completeThrough) {
				fmt.Printf("Skipping weekly %s; week is not complete yet\n", weekStr)
				continue
			}
			generated, err := generateWeekly(*repoPath, monday, true)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				failed = true
				continue
			}
			if generated {
				changed = append(changed, filepath.Join("weekly", weekStr+".md"))
			}
		}
	}

	if len(changed) == 0 {
		if failed {
			return 1
		}
		fmt.Println("No missing devlogs found.")
		return 0
	}

	if err := gitCommitAndPushMany(*repoPath, changed, catchUpCommitMessage(generatedDates, end)); err != nil {
		fmt.Fprintf(os.Stderr, "error committing: %v\n", err)
		return 1
	}
	if failed {
		return 1
	}

	fmt.Printf("Done: filled %d devlog artifact(s)\n", len(changed))
	return 0
}

func catchUpCommitMessage(generatedDates []time.Time, end time.Time) string {
	if len(generatedDates) == 0 {
		return "devlog catch-up"
	}

	if len(generatedDates) == 1 && sameDate(generatedDates[0], end) {
		return "devlog: " + generatedDates[0].Format("2006-01-02")
	}

	if len(generatedDates) == 1 {
		return "devlog catch-up: " + generatedDates[0].Format("2006-01-02")
	}

	first := generatedDates[0]
	last := generatedDates[len(generatedDates)-1]
	return fmt.Sprintf("devlog catch-up: %s to %s", first.Format("2006-01-02"), last.Format("2006-01-02"))
}

func sameDate(a, b time.Time) bool {
	return a.Format("2006-01-02") == b.Format("2006-01-02")
}

// --- weekly ---

func runWeekly(args []string) int {
	fs := flag.NewFlagSet("weekly", flag.ExitOnError)
	repoPath := fs.String("repo", "", "Path to the journal git repo (required)")
	dateStr := fs.String("date", sevenDaysAgo(), "Any date in the target week (YYYY-MM-DD)")
	force := fs.Bool("force", false, "Regenerate weekly devlog even if it already exists")
	fs.Parse(args)

	if err := gitSync(*repoPath); err != nil {
		fmt.Fprintf(os.Stderr, "error syncing journal: %v\n", err)
		return 1
	}

	refDate, err := time.Parse("2006-01-02", *dateStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid date: %s\n", *dateStr)
		return 1
	}

	generated, err := generateWeekly(*repoPath, weekday(refDate, time.Monday), *force)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if !generated {
		return 0
	}

	weekStr := isoWeekString(weekday(refDate, time.Monday))
	if err := gitCommitAndPush(*repoPath, filepath.Join("weekly", weekStr+".md"), "weekly: "+weekStr); err != nil {
		fmt.Fprintf(os.Stderr, "error committing: %v\n", err)
		return 1
	}

	fmt.Printf("Done: %s\n", filepath.Join(*repoPath, "weekly", weekStr+".md"))
	return 0
}

func generateWeekly(repoPath string, monday time.Time, force bool) (bool, error) {
	friday := monday.AddDate(0, 0, 4)
	sunday := monday.AddDate(0, 0, 6)
	weekStr := isoWeekString(monday)

	monStr := monday.Format("2006-01-02")
	friStr := friday.Format("2006-01-02")
	sunStr := sunday.Format("2006-01-02")

	outfile := filepath.Join(repoPath, "weekly", weekStr+".md")
	if fileExists(outfile) && !force {
		fmt.Printf("Weekly devlog for %s already exists: %s\n", weekStr, outfile)
		return false, nil
	}

	fmt.Printf("Generating weekly devlog for %s (%s to %s)...\n", weekStr, monStr, sunStr)

	// Collect daily entries split by weekday/weekend
	var weekdayEntries, weekendEntries strings.Builder
	hasContent := false

	for d := monday; !d.After(sunday); d = d.AddDate(0, 0, 1) {
		ds := d.Format("2006-01-02")
		daily := filepath.Join(repoPath, "devlog", ds+".md")
		data, err := os.ReadFile(daily)
		if err != nil {
			fmt.Printf("  No entry for %s, skipping\n", ds)
			continue
		}
		content := stripReported(string(data))
		if !strings.Contains(content, "No activity.") {
			hasContent = true
		}
		if d.Weekday() >= time.Monday && d.Weekday() <= time.Friday {
			weekdayEntries.WriteString(content)
			weekdayEntries.WriteString("\n\n---\n\n")
		} else {
			weekendEntries.WriteString(content)
			weekendEntries.WriteString("\n\n---\n\n")
		}
	}

	if weekdayEntries.Len() == 0 && weekendEntries.Len() == 0 {
		fmt.Printf("No daily devlogs found for %s\n", weekStr)
		return false, nil
	}

	mustMkdir(filepath.Dir(outfile))

	if !hasContent {
		content := fmt.Sprintf("---\ndate: %s\nweek: %s\ntags: alcxyz, devlog, weekly\n---\n# Week %s — %s to %s\n\nNo activity.\n",
			monStr, weekStr, weekStr, monStr, sunStr)
		if err := os.WriteFile(outfile, []byte(content), 0644); err != nil {
			return false, fmt.Errorf("error writing file: %w", err)
		}
		fmt.Printf("No activity for %s.\n", weekStr)
	} else {
		weStr := weekendEntries.String()
		if weStr == "" {
			weStr = "No weekend entries."
		}
		prompt := buildWeeklyPrompt(monStr, friStr, sunStr, weekStr, weekdayEntries.String(), weStr)
		if err := runLLM(prompt, outfile); err != nil {
			return false, fmt.Errorf("error running LLM for %s: %w", weekStr, err)
		}

		// Append raw daily entries below the summary
		summary, err := os.ReadFile(outfile)
		if err != nil {
			return false, fmt.Errorf("error reading summary: %w", err)
		}

		var stitched strings.Builder
		stitched.Write(summary)
		stitched.WriteString("\n\n---\n\n# Daily entries\n")

		for d := monday; !d.After(sunday); d = d.AddDate(0, 0, 1) {
			ds := d.Format("2006-01-02")
			daily := filepath.Join(repoPath, "devlog", ds+".md")
			data, err := os.ReadFile(daily)
			if err != nil {
				continue
			}
			stitched.WriteString("\n" + weeklyDayMarker(ds) + "\n")
			stitched.WriteString(stripReported(string(data)))
			stitched.WriteString("\n\n---\n")
		}

		if err := os.WriteFile(outfile, []byte(stitched.String()), 0644); err != nil {
			return false, fmt.Errorf("error writing stitched file: %w", err)
		}
	}

	return true, nil
}

// weeklyDayMarker precedes each daily entry stitched into a weekly summary,
// so completeness does not depend on model-written text, which also mentions
// neighbouring dates.
func weeklyDayMarker(ds string) string {
	return "<!-- devlog-day: " + ds + " -->"
}

// weeklyMissesDaily reports whether the week's summary is missing, or lacks a
// daily entry with activity that exists now, for example after a failed
// refresh. Summaries written before the markers existed are matched by the
// daily's "# Devlog — date" title. No-activity entries are ignored, because an
// all-quiet week gets a stub summary without them.
func weeklyMissesDaily(repoPath string, monday time.Time) bool {
	weekly, err := os.ReadFile(filepath.Join(repoPath, "weekly", isoWeekString(monday)+".md"))
	missing := err != nil
	marked := strings.Contains(string(weekly), "<!-- devlog-day: ")
	for d := monday; d.Before(monday.AddDate(0, 0, 7)); d = d.AddDate(0, 0, 1) {
		ds := d.Format("2006-01-02")
		daily, err := os.ReadFile(filepath.Join(repoPath, "devlog", ds+".md"))
		if err != nil || strings.Contains(string(daily), "No activity.") {
			continue
		}
		want := weeklyDayMarker(ds)
		if !marked {
			want = "# Devlog — " + ds
		}
		if missing || !strings.Contains(string(weekly), want) {
			return true
		}
	}
	return false
}

func buildWeeklyPrompt(monday, friday, sunday, week, weekdayEntries, weekendEntries string) string {
	return fmt.Sprintf(`You are writing a weekly devlog summary. You are given daily devlog entries for the week, split into weekday (Mon-Fri) and weekend (Sat-Sun) sections.

Your job is to synthesize TWO separate summaries — one for weekdays and one for the weekend. Do NOT repeat daily details; the raw entries will be appended below your summary.

Output ONLY the raw markdown — no code fences, no commentary, no preamble.

Format:
---
date: %s
week: %s
tags: alcxyz, devlog, weekly
---
# Week %s — %s to %s

## Weekdays
(Synthesized narrative of Monday through Friday. 2-4 key themes or threads, what was accomplished, what progressed. Focus on outcomes, not activity.)

## Weekend
(Synthesized narrative of Saturday-Sunday work — what was done, how it relates to or differs from the weekday focus. If no weekend activity, write "No weekend activity." and nothing else in this section.)

## Highlights
- Bullet list of the most significant accomplishments across the whole week (shipped features, completed milestones, resolved blockers)

## Patterns & observations
(Optional — any meta-observations about work patterns, recurring issues, or strategic direction. Omit this section entirely if nothing meaningful to say.)

Rules:
- Output starts with --- (the frontmatter delimiter), nothing before it
- This is a SYNTHESIS, not a concatenation — find the narrative arc
- Do not repeat daily-level commit details; the raw daily entries are appended after your summary
- Focus on outcomes and progress, not activity
- Keep the total length under 400 words
- The tags line in frontmatter is mandatory
- Refer to local files using repository-relative paths in inline code spans, or use forge URLs. Never link to local filesystem paths (including absolute paths, /tmp paths, or file:// URLs).

WEEKDAY ENTRIES (Mon-Fri):
%s

WEEKEND ENTRIES (Sat-Sun):
%s`, monday, week, week, monday, sunday, weekdayEntries, weekendEntries)
}

// --- shared helpers ---

func runLLM(prompt, outfile string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	out, err := callProvider(cfg.Model, prompt)
	if err != nil {
		if cfg.Model.Backup == nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "primary provider failed (%s/%s): %v — trying backup\n",
			cfg.Model.Provider, cfg.Model.Model, err)
		out, err = callProvider(*cfg.Model.Backup, prompt)
		if err != nil {
			return fmt.Errorf("backup provider also failed (%s/%s): %w",
				cfg.Model.Backup.Provider, cfg.Model.Backup.Model, err)
		}
	}

	return os.WriteFile(outfile, out, 0644)
}

func resolveAPIKey(envName string) string {
	if envName == "" {
		return ""
	}
	if v := os.Getenv(envName); v != "" {
		return v
	}
	fileEnv := envName + "_FILE"
	if path := os.Getenv(fileEnv); path != "" {
		data, err := os.ReadFile(path)
		if err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}

func callProvider(cfg ModelConfig, prompt string) ([]byte, error) {
	apiKey := resolveAPIKey(cfg.APIKeyEnv)

	switch cfg.Provider {
	case "anthropic":
		return callWithTransport(cfg.Transport, apiKey != "", func() ([]byte, error) {
			return callAnthropicCLI(cfg.Model, cfg.Effort, prompt)
		}, func() ([]byte, error) {
			return callAnthropicAPI(cfg.Model, apiKey, prompt)
		})
	case "openai":
		return callWithTransport(cfg.Transport, apiKey != "", func() ([]byte, error) {
			return callOpenAICLI(cfg.Model, cfg.Effort, prompt)
		}, func() ([]byte, error) {
			return callOpenAIAPI(cfg.Model, apiKey, prompt)
		})
	default:
		return nil, fmt.Errorf("unsupported provider: %s", cfg.Provider)
	}
}

func callWithTransport(transport string, apiAvailable bool, cliFn, apiFn func() ([]byte, error)) ([]byte, error) {
	switch transport {
	case "cli":
		return cliFn()
	case "api":
		if !apiAvailable {
			return nil, fmt.Errorf("transport api requires api_key_env to resolve")
		}
		return apiFn()
	case "prefer-cli":
		return cliFn()
	case "prefer-api":
		if apiAvailable {
			return apiFn()
		}
		return cliFn()
	default:
		return nil, fmt.Errorf("unsupported transport: %s", transport)
	}
}

// anthropicCLIArgs builds the Claude Code arguments; an empty effort keeps
// the CLI's default.
func anthropicCLIArgs(model, effort string) []string {
	args := []string{"-p", "--model", model}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	return args
}

func callAnthropicCLI(model, effort, prompt string) ([]byte, error) {
	cmd := exec.Command("claude", anthropicCLIArgs(model, effort)...)
	cmd.Stdin = strings.NewReader(prompt)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("claude exited %d: %s", ee.ExitCode(), string(ee.Stderr))
		}
		return nil, err
	}
	return out, nil
}

func callAnthropicAPI(model, apiKey, prompt string) ([]byte, error) {
	reqBody := map[string]interface{}{
		"model":      model,
		"max_tokens": 8192,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic API request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropic API returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	if len(result.Content) == 0 {
		return nil, fmt.Errorf("anthropic API returned empty content")
	}
	return []byte(result.Content[0].Text), nil
}

func callOpenAIAPI(model, apiKey, prompt string) ([]byte, error) {
	reqBody := map[string]interface{}{
		"model": model,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai API request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai API returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("openai API returned no choices")
	}
	return []byte(result.Choices[0].Message.Content), nil
}

// codexArgs builds the codex exec arguments; an empty effort keeps the
// configured default.
func codexArgs(model, effort, outPath string) []string {
	args := []string{"exec",
		"--skip-git-repo-check",
		"--ignore-rules",
		"--ephemeral",
		"-C", os.TempDir(),
		"-m", model,
	}
	if effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}
	return append(args, "-o", outPath, "-")
}

func callOpenAICLI(model, effort, prompt string) ([]byte, error) {
	outFile, err := os.CreateTemp("", "devlog-codex-*.txt")
	if err != nil {
		return nil, fmt.Errorf("create codex output file: %w", err)
	}
	outPath := outFile.Name()
	outFile.Close()
	defer os.Remove(outPath)

	cmd := exec.Command("codex", codexArgs(model, effort, outPath)...)
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("codex exited %d\nstderr: %s\nstdout: %s", ee.ExitCode(), stderr.String(), stdout.String())
		}
		return nil, fmt.Errorf("run codex: %w", err)
	}

	out, err := os.ReadFile(outPath)
	if err != nil {
		return nil, fmt.Errorf("read codex output: %w", err)
	}
	return bytes.TrimSpace(out), nil
}

func gitCommitAndPush(repoPath, relPath, message string) error {
	return gitCommitAndPushMany(repoPath, []string{relPath}, message)
}

func gitCommitAndPushMany(repoPath string, relPaths []string, message string) error {
	git := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoPath
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}

	addArgs := append([]string{"add", "--"}, relPaths...)
	if err := git(addArgs...); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	// Only devlog's own paths are checked and committed; anything else staged
	// in the checkout is left alone.
	diff := exec.Command("git", append([]string{"diff", "--cached", "--quiet", "--"}, relPaths...)...)
	diff.Dir = repoPath
	if err := diff.Run(); err == nil {
		fmt.Println("No git changes to commit.")
		return nil
	} else if _, ok := err.(*exec.ExitError); !ok {
		return fmt.Errorf("git diff --cached: %w", err)
	}
	commitArgs := append([]string{"commit", "-m", message, "--only", "--"}, relPaths...)
	if err := git(commitArgs...); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return gitSync(repoPath)
}

// pullArgs syncs the journal. --no-autostash overrides rebase.autoStash, so
// changes that appear after checkClean make the pull fail instead of being
// stashed.
var pullArgs = []string{"pull", "--rebase", "--no-autostash"}

// gitSync replays local commits on the remote branch and pushes any that are
// pending, including those left by an earlier failed push. The journal is
// also edited elsewhere, so entries are generated from, and pushed onto, the
// current remote state. It never stashes or rewrites uncommitted work: tracked
// files may be in a sensitive transient state (for example decrypted in
// place), so a dirty tree, conflict or rebase in progress fails the run and is
// left for the user.
func gitSync(repoPath string) error {
	if repoPath == "" {
		return fmt.Errorf("the journal repository path is required (-repo)")
	}
	if rebaseInProgress(repoPath) {
		return fmt.Errorf("a rebase is already in progress in %s", repoPath)
	}
	if err := checkClean(repoPath); err != nil {
		return err
	}
	cmd := exec.Command("git", pullArgs...)
	cmd.Dir = repoPath
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if rebaseInProgress(repoPath) {
			abort := exec.Command("git", "rebase", "--abort")
			abort.Dir = repoPath
			abort.Run()
		}
		return fmt.Errorf("git pull --rebase: %w", err)
	}
	ahead := exec.Command("git", "rev-list", "--count", "@{upstream}..HEAD")
	ahead.Dir = repoPath
	out, err := ahead.Output()
	if err != nil {
		return fmt.Errorf("git rev-list: %w", err)
	}
	if strings.TrimSpace(string(out)) == "0" {
		return nil
	}
	push := exec.Command("git", "push")
	push.Dir = repoPath
	push.Stdout = os.Stdout
	push.Stderr = os.Stderr
	if err := push.Run(); err != nil {
		return fmt.Errorf("git push: %w", err)
	}
	return nil
}

func rebaseInProgress(repoPath string) bool {
	for _, name := range []string{"rebase-merge", "rebase-apply"} {
		cmd := exec.Command("git", "rev-parse", "--git-path", name)
		cmd.Dir = repoPath
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		path := strings.TrimSpace(string(out))
		if !filepath.IsAbs(path) {
			path = filepath.Join(repoPath, path)
		}
		if fileExists(path) {
			return true
		}
	}
	return false
}

// checkClean fails when tracked files have uncommitted changes, including
// unresolved conflicts. Untracked files do not block a rebase.
func checkClean(repoPath string) error {
	cmd := exec.Command("git", "status", "--porcelain", "--untracked-files=no")
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	if len(bytes.TrimSpace(out)) > 0 {
		return fmt.Errorf("uncommitted changes to tracked files in %s; commit or discard them", repoPath)
	}
	return nil
}

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func weekday(t time.Time, target time.Weekday) time.Time {
	diff := int(t.Weekday()) - int(target)
	if diff < 0 {
		diff += 7
	}
	return t.AddDate(0, 0, -diff)
}

func sevenDaysAgo() string {
	return time.Now().AddDate(0, 0, -7).Format("2006-01-02")
}

func lastCompleteDevlogDate() time.Time {
	return lastCompleteDevlogDateAt(time.Now())
}

func lastCompleteDevlogDateAt(now time.Time) time.Time {
	// Compare the local clock with 05:00 rather than subtracting five hours,
	// so the boundary stays at 05:00 on days with a DST change.
	day := dateOnly(now)
	if now.In(time.Local).Hour() < 5 {
		day = day.AddDate(0, 0, -1)
	}
	return day.AddDate(0, 0, -1)
}

func weekIsComplete(monday, completeThrough time.Time) bool {
	// CLI dates are parsed in UTC, while the completion boundary is local.
	// Compare calendar labels so Sunday is eligible at Monday 05:00 locally.
	return monday.AddDate(0, 0, 6).Format("2006-01-02") <= completeThrough.Format("2006-01-02")
}

// devlogWindow runs from 05:00 local time to 05:00 the next day, so a day
// with a DST change lasts 23 or 25 hours instead of leaving a gap or overlap.
func devlogWindow(date time.Time) (time.Time, time.Time) {
	start := time.Date(date.Year(), date.Month(), date.Day(), 5, 0, 0, 0, time.Local)
	end := time.Date(date.Year(), date.Month(), date.Day()+1, 5, 0, 0, 0, time.Local)
	return start, end
}

func inDevlogWindow(t, start, end time.Time) bool {
	local := t.In(time.Local)
	return !local.Before(start) && local.Before(end)
}

func formatWindow(start, end time.Time) string {
	return fmt.Sprintf("%s to %s", start.Format("2006-01-02 15:04 MST"), end.Add(-time.Minute).Format("2006-01-02 15:04 MST"))
}

func dateOnly(t time.Time) time.Time {
	local := t.In(time.Local)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.Local)
}

func isoWeekString(date time.Time) string {
	year, week := date.ISOWeek()
	return fmt.Sprintf("%d-W%02d", year, week)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func mustMkdir(path string) {
	os.MkdirAll(path, 0755)
}
