package luna

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

var cockpitWidgetTemplate = mustParseTemplate("cockpit.html", "widget-base.html")

const (
	cockpitQuotesEvery  = 15 * time.Minute
	cockpitLookupsEvery = time.Hour
	cockpitDrawerErrors = 10
)

// update holds the page lock while it fetches, so a hung source can't be allowed the default 15 seconds
var cockpitHTTPClient = &http.Client{Timeout: 8 * time.Second}

var cockpitSecretPattern = regexp.MustCompile(`(?i)(api_?key|token)=[^&\s"]+`)

// Never show URLs on the page or log query strings: they hold API keys, internal addresses and calendar emails
func cockpitErrorText(err error) string {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return "no answer"
	}
	return cockpitSecretPattern.ReplaceAllString(err.Error(), "$1=redacted")
}

// Whole calendar days from a to b, safe across daylight saving changes
func cockpitDaysBetween(a, b time.Time) int {
	from := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	to := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return int(to.Sub(from).Hours() / 24)
}

type cockpitWidget struct {
	widgetBase `yaml:",inline"`
	Apps       []struct {
		Title string          `yaml:"title"`
		URL   string          `yaml:"url"`
		Icon  customIconField `yaml:"icon"`
		Site  string          `yaml:"site"`
		Down  bool            `yaml:"-"`
	} `yaml:"apps"`
	Sites []struct {
		*SiteStatusRequest `yaml:",inline"`
		Title              string `yaml:"title"`
		AltStatusCodes     []int  `yaml:"alt-status-codes"`
	} `yaml:"sites"`
	GitHubToken string `yaml:"github-token"`
	GlitchTip   struct {
		URL   string `yaml:"url"`
		Token string `yaml:"token"`
	} `yaml:"glitchtip"`
	Plane struct {
		URL       string `yaml:"url"`
		Workspace string `yaml:"workspace"`
		Token     string `yaml:"token"`
	} `yaml:"plane"`
	Linear struct {
		Token string `yaml:"token"`
	} `yaml:"linear"`
	Kaneo struct {
		URL      string   `yaml:"url"`
		Token    string   `yaml:"token"`
		Projects []string `yaml:"projects"`
	} `yaml:"kaneo"`
	Invoices []struct {
		URL   string `yaml:"url"`
		Token string `yaml:"token"`
	} `yaml:"invoices"`
	Solidtime struct {
		URL   string `yaml:"url"`
		Host  string `yaml:"host"`
		Token string `yaml:"token"`
	} `yaml:"solidtime"`
	ArrayStatus struct {
		File string `yaml:"file"`
		URL  string `yaml:"url"`
	} `yaml:"array-status"`
	ContainerRestarts struct {
		SockPath string `yaml:"sock-path"`
		URL      string `yaml:"url"`
	} `yaml:"container-restarts"`
	Sol struct {
		URL   string `yaml:"url"`
		Token string `yaml:"token"`
		Link  string `yaml:"link"`
	} `yaml:"sol"`
	SearchURL string `yaml:"search-url"`
	Zones     []struct {
		Timezone string `yaml:"timezone"`
		Label    string `yaml:"label"`
	} `yaml:"zones"`
	Markets []struct {
		marketRequest `yaml:",inline"`
		Provider      string `yaml:"provider"`
		APIKey        string `yaml:"api-key"`
	} `yaml:"markets"`

	Now        []cockpitRow    `yaml:"-"`
	Later      []cockpitRow    `yaml:"-"`
	Failures   []string        `yaml:"-"`
	SiteCount  int             `yaml:"-"`
	SitesDown  []string        `yaml:"-"`
	Hours      cockpitHours    `yaml:"-"`
	Agenda     []calendarEntry `yaml:"-"`
	Calendar   *calendarHub    `yaml:"-"`
	calendarAt int64
	Quotes     marketList `yaml:"-"`
	Updated    time.Time  `yaml:"-"`
	quotesAt   map[string]time.Time
	lookupsAt  time.Time
	lookups    cockpitLookups
}

// What the services say about themselves, so config only needs an address and a token
type cockpitLookups struct {
	mu        sync.Mutex
	orgs      []string
	projects  []cockpitProject
	companies map[int]cockpitCompany
	solidOrg  string
	weekStart time.Weekday
	zone      *time.Location
}

type cockpitProject struct {
	ID         string
	Identifier string
	Name       string
}

type cockpitCompany struct {
	Name       string
	Currency   string
	CurrencyID string
	// currency id to code, for totals in a currency other than the company's
	Codes map[string]string
}

type cockpitItem struct {
	Title  string
	Tag    string
	URL    string
	Tone   string
	Due    string
	Prefix string
}

type cockpitSegment struct {
	Flex    float64
	Color   string
	Opacity float64
}

type cockpitRow struct {
	Kind  string
	Group string
	Tone  string
	Big   string
	Label string
	Sub   string
	Note  string
	Noted string
	Hint  string
	Items []cockpitItem
	Stack []cockpitSegment
	Pips  []string
	Spark []int
}

type cockpitHours struct {
	Week  float64
	Today float64
	Days  []cockpitDay
	Error string
}

type cockpitDay struct {
	Date   string
	Hours  float64
	Height int
}

func (widget *cockpitWidget) initialize() error {
	widget.withTitle("Home").withCacheDuration(3 * time.Minute)
	widget.HideHeader = true
	if widget.SearchURL == "" {
		widget.SearchURL = "https://duckduckgo.com/?q={QUERY}"
	}
	return nil
}

// The first update after a restart can land before the calendars are read, which would
// leave Home empty for the 3 minute cache
func (widget *cockpitWidget) calendarChanged() bool {
	return widget.Providers != nil && widget.Providers.calendar != nil && widget.Providers.calendar.Version() != widget.calendarAt
}

func (widget *cockpitWidget) Render() template.HTML {
	return widget.renderTemplate(widget, cockpitWidgetTemplate)
}

func cockpitRequest(method, target string, headers map[string]string, body any) (*http.Request, error) {
	var reader *bytes.Reader = bytes.NewReader(nil)
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	return request, nil
}

func cockpitFetch(request *http.Request) (gjson.Result, error) {
	response, err := cockpitHTTPClient.Do(request)
	if err != nil {
		return gjson.Result{}, err
	}
	defer response.Body.Close()

	var buffer bytes.Buffer
	if _, err := buffer.ReadFrom(response.Body); err != nil {
		return gjson.Result{}, err
	}
	if response.StatusCode != http.StatusOK {
		return gjson.Result{}, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	if !gjson.ValidBytes(buffer.Bytes()) {
		return gjson.Result{}, errors.New("invalid JSON")
	}
	return gjson.ParseBytes(buffer.Bytes()), nil
}

func (widget *cockpitWidget) update(ctx context.Context) {
	if time.Since(widget.lookupsAt) >= cockpitLookupsEvery {
		widget.lookups = cockpitLookups{companies: map[int]cockpitCompany{}}
		widget.lookupsAt = time.Now()
	}
	now := time.Now()
	if widget.lookups.zone != nil {
		now = now.In(widget.lookups.zone)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var rows []cockpitRow
	var failures []string

	run := func(name string, enabled bool, fetch func() ([]cockpitRow, error)) {
		if !enabled {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := fetch()
			mu.Lock()
			defer mu.Unlock()
			rows = append(rows, result...)
			if err != nil {
				text := cockpitErrorText(err)
				slog.Error("Cockpit source failed", "source", name, "error", text)
				failures = append(failures, name+": "+text)
			}
		}()
	}

	run("GitHub", widget.GitHubToken != "", widget.fetchGitHub)
	run("GitHub activity", widget.GitHubToken != "", widget.fetchGitHubActivity)
	run("GlitchTip", widget.GlitchTip.URL != "", func() ([]cockpitRow, error) { return widget.fetchGlitchTip(now) })
	run("Plane", widget.Plane.URL != "", func() ([]cockpitRow, error) { return widget.fetchPlane(now) })
	run("Linear", widget.Linear.Token != "", func() ([]cockpitRow, error) { return widget.fetchLinear(now) })
	run("Kaneo", widget.Kaneo.URL != "", func() ([]cockpitRow, error) { return widget.fetchKaneo(now) })
	run("Array", widget.ArrayStatus.File != "", func() ([]cockpitRow, error) { return widget.fetchArrayStatus(now) })
	run("Containers", widget.ContainerRestarts.SockPath != "", func() ([]cockpitRow, error) { return widget.fetchContainerRestarts(now) })
	run("Sol", widget.Sol.URL != "", func() ([]cockpitRow, error) { return widget.fetchSol(now) })
	for i := range widget.Invoices {
		i := i
		run(fmt.Sprintf("Invoice Ninja %d", i+1), true, func() ([]cockpitRow, error) { return widget.fetchInvoices(i, now) })
	}

	var hours cockpitHours
	var next []calendarEntry
	var quotes marketList
	var down, downURLs []string

	wg.Add(3)
	go func() {
		defer wg.Done()
		var err error
		if hours, err = widget.fetchHours(now); err != nil {
			text := cockpitErrorText(err)
			slog.Error("Cockpit hours failed", "error", text)
			hours.Error = "Solidtime: " + text
		}
	}()
	go func() {
		defer wg.Done()
		if widget.Providers == nil || widget.Providers.calendar == nil {
			return
		}
		widget.calendarAt = widget.Providers.calendar.Version()
		next = widget.agenda(widget.Providers.calendar, now)
		if errs := widget.Providers.calendar.Errors(); len(errs) > 0 {
			mu.Lock()
			failures = append(failures, errs...)
			mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		quotes = widget.fetchQuotes(now)
	}()

	requests := make([]*SiteStatusRequest, len(widget.Sites))
	for i := range widget.Sites {
		requests[i] = widget.Sites[i].SiteStatusRequest
	}
	statuses, err := fetchStatusForSites(requests)
	wg.Wait()

	if err != nil {
		failures = append(failures, "Sites: "+cockpitErrorText(err))
	} else {
		for i := range widget.Sites {
			status := statuses[i]
			if slices.Contains(widget.Sites[i].AltStatusCodes, status.Code) {
				continue
			}
			if status.Code >= 400 || status.Error != nil {
				down = append(down, widget.Sites[i].Title)
				downURLs = append(downURLs, widget.Sites[i].DefaultURL)
			}
		}
	}

	if len(down) > 0 {
		items := make([]cockpitItem, len(down))
		for i, title := range down {
			items[i] = cockpitItem{Title: title, Tag: "not responding", Tone: "hot", URL: downURLs[i]}
		}
		rows = append(rows, cockpitRow{
			Kind: "down", Group: "down", Tone: "hot", Big: strconv.Itoa(len(down)),
			Label: pluralWord(len(down), "site down", "sites down"), Sub: strings.Join(down, ", "), Hint: "See sites", Items: items,
		})
	}

	order := map[string]int{"down": 0, "money": 1, "fail": 2, "sec": 2, "review": 3, "reply": 3, "err": 4, "iss": 5, "owed": 6, "draft": 7}
	// Sources finish in any order, so break ties on Group to keep rows from swapping between updates
	slices.SortStableFunc(rows, func(a, b cockpitRow) int {
		if order[a.Kind] != order[b.Kind] {
			return order[a.Kind] - order[b.Kind]
		}
		return strings.Compare(a.Group, b.Group)
	})

	var needs, later []cockpitRow
	for _, row := range rows {
		if row.Tone != "" {
			needs = append(needs, row)
		} else {
			later = append(later, row)
		}
	}

	slices.Sort(failures)
	widget.renderMu.Lock()
	for i := range widget.Apps {
		widget.Apps[i].Down = slices.Contains(down, widget.Apps[i].Title) || slices.Contains(down, widget.Apps[i].Site)
	}
	widget.Now = needs
	widget.Later = later
	widget.Failures = failures
	widget.SiteCount = len(widget.Sites)
	widget.SitesDown = down
	widget.Hours = hours
	widget.Agenda = next
	if widget.Providers != nil {
		widget.Calendar = widget.Providers.calendar
	}
	widget.Quotes = quotes
	widget.Updated = now
	widget.withError(nil)
	widget.renderMu.Unlock()
	widget.scheduleNextUpdate()

	// page.js refetches and morphs this widget in every open tab
	publishEvent("custom-api:data_changed", map[string]any{"widget_id": widget.GetID(), "title": widget.Title})
}

func (widget *cockpitWidget) fetchArrayStatus(now time.Time) ([]cockpitRow, error) {
	_, problems, err := readArrayStatus(widget.ArrayStatus.File, now)
	if err != nil {
		return nil, err
	}
	if len(problems) == 0 {
		return nil, nil
	}

	items := make([]cockpitItem, len(problems))
	summary := make([]string, len(problems))
	for i, problem := range problems {
		items[i] = cockpitItem{Title: problem.Name, Tag: problem.Status, Tone: "hot", URL: widget.ArrayStatus.URL}
		summary[i] = problem.Name + " " + problem.Status
	}

	return []cockpitRow{{
		Kind: "down", Group: "array", Tone: "hot", Big: strconv.Itoa(len(problems)),
		Label: pluralWord(len(problems), "disk problem", "disk problems"), Sub: strings.Join(summary, ", "), Hint: "See disks", Items: items,
	}}, nil
}

func (widget *cockpitWidget) fetchContainerRestarts(now time.Time) ([]cockpitRow, error) {
	restarts, err := containerRestarts.update(widget.ContainerRestarts.SockPath, now)
	if err != nil {
		return nil, err
	}
	if len(restarts) == 0 {
		return nil, nil
	}

	items := make([]cockpitItem, len(restarts))
	summary := make([]string, len(restarts))
	for i, restart := range restarts {
		times := pluralWord(restart.Count, "once", strconv.Itoa(restart.Count)+" times")
		items[i] = cockpitItem{Title: restart.Name, Tag: times, Tone: "warn", URL: widget.ContainerRestarts.URL}
		summary[i] = restart.Name + " " + times
	}

	return []cockpitRow{{
		Kind: "down", Group: "restarts", Tone: "warn", Big: strconv.Itoa(len(restarts)),
		Label: pluralWord(len(restarts), "container restarted", "containers restarted"), Sub: strings.Join(summary, ", "), Hint: "See containers", Items: items,
	}}, nil
}

// Sol is the personal assistant; its status webhook reports the last email digest.
// Emails waiting on Dor go in Needs you as amber, an empty digest stays in Can wait
// with its age so a Sol that stopped running is still visible, and a missed slot is red.
func (widget *cockpitWidget) fetchSol(now time.Time) ([]cockpitRow, error) {
	request, err := cockpitRequest(http.MethodGet, widget.Sol.URL, map[string]string{"X-Status-Token": widget.Sol.Token}, nil)
	if err != nil {
		return nil, err
	}
	status, err := cockpitFetch(request)
	if err != nil {
		return nil, err
	}
	if status.Get("n8n").String() != "up" {
		return nil, errors.New("n8n is not up")
	}
	last := status.Get("lastDigest")
	missed := "The digest did not run"
	if due, err := time.Parse(time.RFC3339, status.Get("dueSlot").String()); err == nil {
		missed = fmt.Sprintf("The %s digest did not run", due.Format("15:04"))
	}
	if !last.IsObject() {
		if status.Get("overdue").Bool() {
			return []cockpitRow{{Kind: "reply", Group: "sol", Tone: "hot", Big: "0", Label: "digests from Sol", Sub: missed}}, nil
		}
		return nil, nil
	}
	at, err := time.Parse(time.RFC3339, last.Get("at").String())
	if err != nil {
		return nil, errors.New("digest has no time")
	}

	waiting := int(last.Get("waiting").Int())
	emails := int(last.Get("emails").Int())
	link := widget.Sol.Link
	if link == "" {
		link = "/infra"
	}
	var items []cockpitItem
	for _, digest := range status.Get("digests").Array() {
		n := int(digest.Get("waiting").Int())
		item := cockpitItem{
			Title: digest.Get("label").String(),
			Tag:   fmt.Sprintf("%d of %d waiting", n, digest.Get("emails").Int()),
			URL:   link,
		}
		if n > 0 {
			item.Tone = "warn"
		}
		items = append(items, item)
	}

	row := cockpitRow{
		Kind: "reply", Group: "sol", Big: strconv.Itoa(waiting),
		Label: pluralWord(waiting, "email waiting in Sol", "emails waiting in Sol"),
		Sub:   fmt.Sprintf("%s read in the digest %s ago", pluralWord(emails, "1 email", strconv.Itoa(emails)+" emails"), cockpitAge(now.Sub(at))),
		Hint:  "See digests", Items: items,
	}
	if waiting > 0 {
		row.Tone = "warn"
	}
	// Sol marks a scheduled slot with no digest 75 minutes in as overdue (PA-86), so a
	// good digest from yesterday no longer reads as healthy.
	if status.Get("overdue").Bool() {
		row.Tone = "hot"
		row.Sub = fmt.Sprintf("%s, last one %s ago", missed, cockpitAge(now.Sub(at)))
	}
	return []cockpitRow{row}, nil
}

func cockpitAge(d time.Duration) string {
	switch {
	case d < time.Hour:
		return strconv.Itoa(max(int(d.Minutes()), 0)) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h"
	default:
		return strconv.Itoa(int(d.Hours()/24)) + "d"
	}
}

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (widget *cockpitWidget) fetchGitHub() ([]cockpitRow, error) {
	const query = `{
mine:search(query:"is:pr is:open author:@me archived:false",type:ISSUE,first:50){nodes{...on PullRequest{title url repository{name nameWithOwner} commits(last:1){nodes{commit{statusCheckRollup{state}}}}}}}
review:search(query:"is:pr is:open review-requested:@me archived:false",type:ISSUE,first:30){nodes{...on PullRequest{title url repository{name nameWithOwner}}}}
}`
	request, err := cockpitRequest("POST", "https://api.github.com/graphql",
		map[string]string{"Authorization": "Bearer " + widget.GitHubToken}, map[string]string{"query": query})
	if err != nil {
		return nil, err
	}
	data, err := cockpitFetch(request)
	if err != nil {
		return nil, err
	}
	if !data.Get("data.mine").Exists() {
		return nil, errors.New("GitHub sent no data")
	}
	// GitHub answers 200 with both data and errors when the token can't read some PRs
	var partial error
	if data.Get("errors").Exists() {
		partial = errors.New("some PRs are hidden, the token can't read them")
	}

	var rows []cockpitRow
	var failing, pips []string
	var failItems, reviewItems []cockpitItem
	repos := map[string]bool{}
	running, open := 0, 0

	for _, node := range data.Get("data.mine.nodes").Array() {
		if node.Get("title").String() == "" {
			continue
		}
		open++
		state := node.Get("commits.nodes.0.commit.statusCheckRollup.state").String()
		if state == "FAILURE" || state == "ERROR" {
			failing = append(failing, node.Get("title").String())
			repos[node.Get("repository.name").String()] = true
			failItems = append(failItems, cockpitItem{
				Title: node.Get("title").String(), Tag: node.Get("repository.name").String(),
				URL: node.Get("url").String(), Tone: "hot",
			})
		} else if state == "PENDING" {
			running++
		}
	}

	for i := 0; i < open; i++ {
		switch {
		case i < len(failing):
			pips = append(pips, "hot")
		case i < len(failing)+running:
			pips = append(pips, "warn")
		default:
			pips = append(pips, "")
		}
	}

	if len(failing) > 0 {
		names := make([]string, 0, len(repos))
		for name := range repos {
			names = append(names, name)
		}
		slices.Sort(names)
		sub := "On " + strings.Join(names, ", ")
		if len(names) == 1 {
			sub = "All on " + names[0]
		}
		rows = append(rows, cockpitRow{
			Kind: "fail", Group: "fail", Tone: "hot", Big: strconv.Itoa(len(failing)),
			Label: pluralWord(len(failing), "PR failing checks", "PRs failing checks"), Sub: sub,
			Hint: "See PRs", Items: failItems, Pips: pips,
		})
	}

	seen := map[string]bool{}
	var reviewRepos []string
	for _, node := range data.Get("data.review.nodes").Array() {
		if node.Get("title").String() == "" {
			continue
		}
		name := node.Get("repository.nameWithOwner").String()
		reviewItems = append(reviewItems, cockpitItem{
			Title: node.Get("title").String(), Tag: name, URL: node.Get("url").String(), Tone: "warn",
		})
		if !seen[name] {
			seen[name] = true
			reviewRepos = append(reviewRepos, name)
		}
	}
	if len(reviewItems) > 0 {
		rows = append(rows, cockpitRow{
			Kind: "review", Group: "review", Tone: "warn", Big: strconv.Itoa(len(reviewItems)),
			Label: pluralWord(len(reviewItems), "review waiting on you", "reviews waiting on you"),
			Sub:   strings.Join(reviewRepos, ", "), Hint: "See reviews", Items: reviewItems,
		})
	}
	return rows, partial
}

// A request of its own: added to the PR query above it ran past the 8 second fetch limit.
func (widget *cockpitWidget) fetchGitHubActivity() ([]cockpitRow, error) {
	since := time.Now().Add(-24 * time.Hour)
	request, err := cockpitRequest("POST", "https://api.github.com/graphql",
		map[string]string{"Authorization": "Bearer " + widget.GitHubToken}, map[string]string{"query": "{" + cockpitGitHubActivityQuery(since) + "}"})
	if err != nil {
		return nil, err
	}
	data, err := cockpitFetch(request)
	if err != nil {
		return nil, err
	}
	if !data.Get("data.viewer").Exists() {
		return nil, errors.New("GitHub sent no data")
	}
	var partial error
	if data.Get("errors").Exists() {
		partial = errors.New("some activity is hidden, the token can't read it")
	}
	return cockpitGitHubActivity(data.Get("data"), since), partial
}

// What other people did on GitHub (LUNA-21): replies, reviews, mentions and assignments in the last
// 24 hours on any thread Dor is part of, the latest commit failing on a default branch, and open
// Dependabot alerts. Bots are left out, since Claude's PRs draw Devin and Copilot reviews that need
// nothing from Dor.
func cockpitGitHubActivityQuery(since time.Time) string {
	author := `author{__typename login}`
	return fmt.Sprintf(`involved:search(query:"involves:@me updated:>=%s archived:false sort:updated-desc",type:ISSUE,first:50){nodes{
...on PullRequest{title url createdAt %[2]s repository{nameWithOwner} comments(last:20){nodes{createdAt %[2]s}} reviews(last:20){nodes{state submittedAt %[2]s}}}
...on Issue{title url createdAt %[2]s repository{nameWithOwner} comments(last:20){nodes{createdAt %[2]s}}}}}
viewer{login repositories(first:30,ownerAffiliations:OWNER,isArchived:false,orderBy:{field:PUSHED_AT,direction:DESC}){nodes{
name url pushedAt defaultBranchRef{name target{...on Commit{statusCheckRollup{state}}}}
vulnerabilityAlerts(states:OPEN,first:20){nodes{securityVulnerability{severity package{name} advisory{summary}}}}}}}`,
		since.UTC().Format("2006-01-02"), author)
}

func cockpitGitHubActivity(data gjson.Result, since time.Time) []cockpitRow {
	me := data.Get("viewer.login").String()
	other := func(author gjson.Result) bool {
		return author.Get("login").String() != "" && author.Get("login").String() != me && author.Get("__typename").String() != "Bot"
	}
	recent := func(at string) bool {
		t, err := time.Parse(time.RFC3339, at)
		return err == nil && t.After(since)
	}

	var rows []cockpitRow
	var replyItems []cockpitItem
	var people []string
	for _, node := range data.Get("involved.nodes").Array() {
		if node.Get("title").String() == "" {
			continue
		}
		// Per person, in the order they first acted: "cjroth: 2 comments, approved"
		var order []string
		did := map[string][]string{}
		comments := map[string]int{}
		note := func(who, what string) {
			if _, ok := did[who]; !ok {
				order = append(order, who)
				did[who] = nil
			}
			if what != "" {
				did[who] = append(did[who], what)
			}
		}
		isPR := node.Get("reviews").Exists()
		// A PR someone opened for Dor shows in the review row already
		if !isPR && other(node.Get("author")) && recent(node.Get("createdAt").String()) {
			note(node.Get("author.login").String(), "opened")
		}
		for _, review := range node.Get("reviews.nodes").Array() {
			if !other(review.Get("author")) || !recent(review.Get("submittedAt").String()) {
				continue
			}
			switch review.Get("state").String() {
			case "APPROVED":
				note(review.Get("author.login").String(), "approved")
			case "CHANGES_REQUESTED":
				note(review.Get("author.login").String(), "asked for changes")
			default:
				note(review.Get("author.login").String(), "reviewed")
			}
		}
		for _, comment := range node.Get("comments.nodes").Array() {
			if other(comment.Get("author")) && recent(comment.Get("createdAt").String()) {
				note(comment.Get("author.login").String(), "")
				comments[comment.Get("author.login").String()]++
			}
		}
		if len(order) == 0 {
			continue
		}
		var parts []string
		for _, who := range order {
			what := did[who]
			if n := comments[who]; n > 0 {
				what = append(what, strconv.Itoa(n)+" "+pluralWord(n, "comment", "comments"))
			}
			parts = append(parts, who+": "+strings.Join(what, ", "))
			if !slices.Contains(people, who) {
				people = append(people, who)
			}
		}
		replyItems = append(replyItems, cockpitItem{
			Title: node.Get("title").String(), Tag: node.Get("repository.nameWithOwner").String() + " · " + strings.Join(parts, "; "),
			URL: node.Get("url").String(), Tone: "warn",
		})
	}
	if len(replyItems) > 0 {
		rows = append(rows, cockpitRow{
			Kind: "reply", Group: "reply", Tone: "warn", Big: strconv.Itoa(len(replyItems)),
			Label: pluralWord(len(replyItems), "GitHub thread with replies", "GitHub threads with replies"),
			Sub:   "From " + strings.Join(people, ", ") + ", last 24 hours", Hint: "See threads", Items: replyItems,
		})
	}

	var mainItems, alertItems []cockpitItem
	var mainRepos, alertRepos []string
	severe := false
	monthAgo := time.Now().Add(-30 * 24 * time.Hour)
	for _, repo := range data.Get("viewer.repositories.nodes").Array() {
		name, link := repo.Get("name").String(), repo.Get("url").String()
		pushed, _ := time.Parse(time.RFC3339, repo.Get("pushedAt").String())
		state := repo.Get("defaultBranchRef.target.statusCheckRollup.state").String()
		if pushed.After(monthAgo) && (state == "FAILURE" || state == "ERROR") {
			branch := repo.Get("defaultBranchRef.name").String()
			mainRepos = append(mainRepos, name)
			mainItems = append(mainItems, cockpitItem{Title: name + " " + branch, Tag: "checks failing", URL: link + "/actions", Tone: "hot"})
		}
		alerts := repo.Get("vulnerabilityAlerts.nodes").Array()
		if len(alerts) > 0 {
			alertRepos = append(alertRepos, name)
		}
		for _, alert := range alerts {
			severity := strings.ToLower(alert.Get("securityVulnerability.severity").String())
			tone := "warn"
			if severity == "critical" || severity == "high" {
				tone, severe = "hot", true
			}
			alertItems = append(alertItems, cockpitItem{
				Title: alert.Get("securityVulnerability.package.name").String() + ": " + alert.Get("securityVulnerability.advisory.summary").String(),
				Tag:   name + " · " + severity, URL: link + "/security/dependabot", Tone: tone,
			})
		}
	}
	if len(mainItems) > 0 {
		rows = append(rows, cockpitRow{
			Kind: "fail", Group: "fail-main", Tone: "hot", Big: strconv.Itoa(len(mainItems)),
			Label: pluralWord(len(mainItems), "default branch failing", "default branches failing"),
			Sub:   "On " + strings.Join(mainRepos, ", "), Hint: "See runs", Items: mainItems,
		})
	}
	if len(alertItems) > 0 {
		tone := "warn"
		if severe {
			tone = "hot"
		}
		rows = append(rows, cockpitRow{
			Kind: "sec", Group: "sec", Tone: tone, Big: strconv.Itoa(len(alertItems)),
			Label: pluralWord(len(alertItems), "Dependabot alert", "Dependabot alerts"),
			Sub:   "On " + strings.Join(alertRepos, ", "), Hint: "See alerts", Items: alertItems,
		})
	}
	return rows
}

func (widget *cockpitWidget) glitchTipOrgs() ([]string, error) {
	if widget.lookups.orgs != nil {
		return widget.lookups.orgs, nil
	}
	g := widget.GlitchTip
	request, err := cockpitRequest("GET", g.URL+"/api/0/organizations/", map[string]string{"Authorization": "Bearer " + g.Token}, nil)
	if err != nil {
		return nil, err
	}
	data, err := cockpitFetch(request)
	if err != nil {
		return nil, err
	}
	orgs := []string{}
	for _, org := range data.Array() {
		orgs = append(orgs, org.Get("slug").String())
	}
	widget.lookups.orgs = orgs
	return orgs, nil
}

func (widget *cockpitWidget) fetchGlitchTip(now time.Time) ([]cockpitRow, error) {
	g := widget.GlitchTip
	orgs, err := widget.glitchTipOrgs()
	if err != nil {
		return nil, err
	}
	var issues []gjson.Result
	issueOrg := map[string]string{}
	for _, org := range orgs {
		target := fmt.Sprintf("%s/api/0/organizations/%s/issues/?query=%s&limit=100", g.URL, org, url.QueryEscape("is:unresolved"))
		request, err := cockpitRequest("GET", target, map[string]string{"Authorization": "Bearer " + g.Token}, nil)
		if err != nil {
			return nil, err
		}
		data, err := cockpitFetch(request)
		if err != nil {
			return nil, err
		}
		for _, issue := range data.Array() {
			issueOrg[issue.Get("id").String()] = org
			issues = append(issues, issue)
		}
	}

	// The same error lands in several issues, one per release or culprit
	type group struct {
		title, id, project string
		events             int
	}
	var groups []*group
	byTitle := map[string]*group{}
	total := 0
	for _, issue := range issues {
		title := issue.Get("title").String()
		events, _ := strconv.Atoi(issue.Get("count").String())
		total += events
		key := issue.Get("project.slug").String() + "|" + title
		if existing, ok := byTitle[key]; ok {
			existing.events += events
			continue
		}
		g := &group{title: title, id: issue.Get("id").String(), project: issue.Get("project.slug").String(), events: events}
		byTitle[key] = g
		groups = append(groups, g)
	}
	if len(groups) == 0 {
		return nil, nil
	}
	slices.SortStableFunc(groups, func(a, b *group) int { return b.events - a.events })

	items := make([]cockpitItem, len(groups))
	var spark []int
	peak := groups[0].events
	projects := map[string]bool{}
	for i, entry := range groups {
		projects[entry.project] = true
		items[i] = cockpitItem{
			Title: entry.title, Tag: strconv.Itoa(entry.events),
			URL: fmt.Sprintf("%s/%s/issues/%s", g.URL, issueOrg[entry.id], entry.id),
		}
		if i < 6 && peak > 0 {
			spark = append(spark, max(8, entry.events*100/peak))
		}
	}
	if len(items) > cockpitDrawerErrors {
		more := cockpitItem{
			Title: fmt.Sprintf("All %d in GlitchTip", len(items)),
			URL:   ternary(len(orgs) == 1, fmt.Sprintf("%s/%s/issues", g.URL, orgs[0]), g.URL),
		}
		items = append(items[:cockpitDrawerErrors:cockpitDrawerErrors], more)
	}

	sub := intl.Sprintf("%d events", total)
	if len(projects) == 1 {
		sub += ", " + groups[0].project
	} else {
		sub += fmt.Sprintf(", %d projects", len(projects))
	}
	return []cockpitRow{{
		Kind: "err", Group: "err", Big: strconv.Itoa(len(groups)), Label: pluralWord(len(groups), "error", "errors"),
		Sub: sub, Hint: "See errors", Items: items, Spark: spark,
	}}, nil
}

func (widget *cockpitWidget) planeProjects() ([]cockpitProject, error) {
	if widget.lookups.projects != nil {
		return widget.lookups.projects, nil
	}
	p := widget.Plane
	request, err := cockpitRequest("GET", fmt.Sprintf("%s/api/v1/workspaces/%s/projects/", p.URL, p.Workspace), map[string]string{"X-API-Key": p.Token}, nil)
	if err != nil {
		return nil, err
	}
	data, err := cockpitFetch(request)
	if err != nil {
		return nil, err
	}
	projects := []cockpitProject{}
	for _, project := range data.Get("results").Array() {
		if project.Get("archived_at").String() != "" {
			continue
		}
		projects = append(projects, cockpitProject{
			ID: project.Get("id").String(), Identifier: project.Get("identifier").String(), Name: project.Get("name").String(),
		})
	}
	widget.lookups.projects = projects
	return projects, nil
}

func (widget *cockpitWidget) fetchPlane(now time.Time) ([]cockpitRow, error) {
	projects, err := widget.planeProjects()
	if err != nil {
		return nil, err
	}
	var rows []cockpitRow
	for _, project := range projects {
		row, err := widget.fetchPlaneProject(project, now)
		if err != nil {
			return rows, err
		}
		if row != nil {
			rows = append(rows, *row)
		}
	}
	return rows, nil
}

func (widget *cockpitWidget) fetchPlaneProject(project cockpitProject, now time.Time) (*cockpitRow, error) {
	p := widget.Plane
	target := fmt.Sprintf("%s/api/v1/workspaces/%s/projects/%s/issues/?per_page=100&order_by=-updated_at&expand=state", p.URL, p.Workspace, project.ID)
	request, err := cockpitRequest("GET", target, map[string]string{"X-API-Key": p.Token}, nil)
	if err != nil {
		return nil, err
	}
	data, err := cockpitFetch(request)
	if err != nil {
		return nil, err
	}

	var tickets []cockpitTicket
	for _, issue := range data.Get("results").Array() {
		group := issue.Get("state.group").String()
		if group != "backlog" && group != "started" && group != "unstarted" {
			continue
		}
		seq := issue.Get("sequence_id").String()
		tickets = append(tickets, cockpitTicket{
			cockpitItem: cockpitTicketItem(project.Identifier+"-"+seq, issue.Get("name").String(), issue.Get("state.name").String(),
				fmt.Sprintf("%s/%s/browse/%s-%s/", p.URL, p.Workspace, project.Identifier, seq), issue.Get("target_date").String()),
			Started: group == "started",
			Backlog: group == "backlog",
		})
	}

	row := cockpitTicketRow("iss-"+project.Identifier, project.Name, tickets, now)
	if row != nil && data.Get("next_page_results").Bool() {
		row.Sub += ", older issues not shown"
	}
	return row, nil
}

func startOfCockpitDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

func (widget *cockpitWidget) invoiceCompany(index int) (cockpitCompany, error) {
	widget.lookups.mu.Lock()
	known, ok := widget.lookups.companies[index]
	widget.lookups.mu.Unlock()
	if ok {
		return known, nil
	}
	source := widget.Invoices[index]
	headers := map[string]string{"X-API-TOKEN": source.Token, "X-Requested-With": "XMLHttpRequest"}
	request, err := cockpitRequest("POST", source.URL+"/api/v1/companies/current", headers, map[string]string{})
	if err != nil {
		return cockpitCompany{}, err
	}
	current, err := cockpitFetch(request)
	if err != nil {
		return cockpitCompany{}, err
	}
	request, err = cockpitRequest("GET", source.URL+"/api/v1/statics", headers, nil)
	if err != nil {
		return cockpitCompany{}, err
	}
	statics, err := cockpitFetch(request)
	if err != nil {
		return cockpitCompany{}, err
	}
	company := cockpitCompany{Name: current.Get("data.settings.name").String(), CurrencyID: current.Get("data.settings.currency_id").String(), Codes: map[string]string{}}
	for _, currency := range statics.Get("currencies").Array() {
		company.Codes[currency.Get("id").String()] = currency.Get("code").String()
	}
	company.Currency = company.Codes[company.CurrencyID]
	// Don't cache a half answer for an hour: totals would label themselves with nothing
	if company.Currency == "" {
		return cockpitCompany{}, errors.New("no company currency")
	}
	if company.Name == "" {
		company.Name = "Invoice Ninja"
	}
	widget.lookups.mu.Lock()
	widget.lookups.companies[index] = company
	widget.lookups.mu.Unlock()
	return company, nil
}

var cockpitCurrencySigns = map[string]string{"USD": "$", "CAD": "CA$", "EUR": "€", "GBP": "£", "ILS": "₪"}

// "$3,275" for the currencies Dor bills in, "MXN 3,275" for the rest
func cockpitMoney(code string, value float64) string {
	minus := ""
	// adding 0 turns a rounded -0 into 0, which would print as "-0"
	value = math.Round(value) + 0
	if value < 0 {
		minus, value = "-", -value
	}
	if sign, ok := cockpitCurrencySigns[code]; ok {
		return minus + sign + intl.Sprintf("%.0f", value)
	}
	return minus + code + " " + intl.Sprintf("%.0f", value)
}

func (widget *cockpitWidget) fetchInvoices(index int, now time.Time) ([]cockpitRow, error) {
	source := widget.Invoices[index]
	company, err := widget.invoiceCompany(index)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{"X-API-TOKEN": source.Token, "X-Requested-With": "XMLHttpRequest"}
	list := func(status string) (gjson.Result, error) {
		target := source.URL + "/api/v1/invoices?per_page=100&status=active&include=client&sort=" + url.QueryEscape("due_date|asc") + "&client_status=" + status
		request, err := cockpitRequest("GET", target, headers, nil)
		if err != nil {
			return gjson.Result{}, err
		}
		return cockpitFetch(request)
	}

	unpaid, err := list("unpaid")
	if err != nil {
		return nil, err
	}
	drafts, err := list("draft")
	if err != nil {
		return nil, err
	}

	lateTotal, owedTotal, draftTotal := 0.0, 0.0, 0.0
	oldest, oldestDate, lateOther, owedOther, draftOther := 0, "", 0, 0, 0
	clients := map[string]bool{}
	var lateItems, owedItems, draftItems []cockpitItem
	var stack []cockpitSegment
	link := func(id string) string { return source.URL + "/invoices/" + id + "/edit" }
	label := func(invoice gjson.Result) string {
		return invoice.Get("client.display_name").String() + " #" + invoice.Get("number").String()
	}
	// Totals are in the currency most open invoices use, which need not be the company's:
	// a Canadian company billing in USD would otherwise show counts and no amounts
	currencyOf := func(invoice gjson.Result) string {
		// a client on the company default has no currency_id of its own
		if id := invoice.Get("client.settings.currency_id").String(); id != "" {
			return id
		}
		return company.CurrencyID
	}
	uses := map[string]int{}
	for _, invoice := range append(unpaid.Get("data").Array(), drafts.Get("data").Array()...) {
		uses[currencyOf(invoice)]++
	}
	mainID := company.CurrencyID
	for id, n := range uses {
		if company.Codes[id] != "" && (n > uses[mainID] || n == uses[mainID] && id < mainID && mainID != company.CurrencyID) {
			mainID = id
		}
	}
	mainCode := company.Codes[mainID]
	counted := func(invoice gjson.Result) bool { return currencyOf(invoice) == mainID }
	amount := func(invoice gjson.Result, value float64) string {
		if counted(invoice) {
			return cockpitMoney(mainCode, value)
		}
		return intl.Sprintf("%.0f", value) + " other currency"
	}

	for _, invoice := range unpaid.Get("data").Array() {
		balance := invoice.Get("balance").Float()
		due, err := time.ParseInLocation("2006-01-02", invoice.Get("due_date").String(), now.Location())
		days := 0
		if err == nil {
			days = cockpitDaysBetween(due, now)
		}
		if err == nil && days > 0 {
			if counted(invoice) {
				lateTotal += balance
				stack = append(stack, cockpitSegment{Flex: balance, Color: "negative", Opacity: ternary(days > 30, 1.0, 0.5)})
			} else {
				lateOther++
			}
			if days > oldest {
				oldest, oldestDate = days, invoice.Get("due_date").String()
			}
			clients[invoice.Get("client.display_name").String()] = true
			lateItems = append(lateItems, cockpitItem{
				Title: label(invoice), Tag: amount(invoice, balance), Prefix: amount(invoice, balance),
				Due: invoice.Get("due_date").String(), URL: link(invoice.Get("id").String()), Tone: "hot",
			})
			continue
		}
		if counted(invoice) {
			owedTotal += balance
		} else {
			owedOther++
		}
		tag := amount(invoice, balance)
		owedItems = append(owedItems, cockpitItem{Title: label(invoice), Tag: tag, Prefix: tag, Due: ternary(err == nil, invoice.Get("due_date").String(), ""), URL: link(invoice.Get("id").String())})
	}
	for _, invoice := range drafts.Get("data").Array() {
		tag := amount(invoice, invoice.Get("amount").Float())
		if counted(invoice) {
			draftTotal += invoice.Get("amount").Float()
		} else {
			draftOther++
		}
		draftItems = append(draftItems, cockpitItem{Title: label(invoice), Tag: tag, URL: link(invoice.Get("id").String())})
	}

	truncated := unpaid.Get("meta.pagination.total").Int() > int64(len(unpaid.Get("data").Array()))
	const otherNote = ", other currencies not counted"
	var rows []cockpitRow
	if len(lateItems) > 0 {
		from := fmt.Sprintf("%d clients", len(clients))
		if len(clients) == 1 {
			for name := range clients {
				from = name
			}
		}
		sub := ""
		if truncated {
			sub = "Over 100 unpaid, total too low"
		}
		big, what := cockpitMoney(mainCode, lateTotal), "overdue, "+from
		if lateOther == len(lateItems) {
			big, what = strconv.Itoa(lateOther), pluralWord(lateOther, "invoice", "invoices")+" late from "+from
		} else if lateOther > 0 {
			sub = strings.TrimPrefix(sub+otherNote, ", ")
		}
		rows = append(rows, cockpitRow{
			Kind: "money", Group: fmt.Sprintf("money-%d", index), Tone: "hot", Big: big,
			Label: what, Sub: sub, Note: "oldest", Noted: oldestDate, Hint: "See invoices", Items: lateItems, Stack: stack,
		})
	}
	if len(owedItems) > 0 {
		sub := company.Name
		if owedOther > 0 {
			sub += otherNote
		}
		if truncated {
			sub += ", over 100 unpaid, total too low"
		}
		big, what := cockpitMoney(mainCode, owedTotal), "not due yet"
		if owedOther == len(owedItems) {
			big, what = strconv.Itoa(owedOther), pluralWord(owedOther, "invoice", "invoices")+" not due yet"
		}
		rows = append(rows, cockpitRow{
			Kind: "owed", Group: fmt.Sprintf("owed-%d", index), Big: big, Label: what,
			Sub: sub, Hint: "See invoices", Items: owedItems,
		})
	}
	if len(draftItems) > 0 {
		sub := fmt.Sprintf("%d not sent, %s", len(draftItems), company.Name)
		if draftOther > 0 {
			sub += otherNote
		}
		big, what := cockpitMoney(mainCode, draftTotal), "in draft"
		if draftOther == len(draftItems) {
			big, what = strconv.Itoa(draftOther), pluralWord(draftOther, "draft", "drafts")+" in other currencies"
		}
		rows = append(rows, cockpitRow{
			Kind: "draft", Group: fmt.Sprintf("draft-%d", index), Big: big, Label: what,
			Sub: sub, Hint: "See drafts", Items: draftItems,
		})
	}
	return rows, nil
}

func (widget *cockpitWidget) solidtimeRequest(path string) (gjson.Result, error) {
	s := widget.Solidtime
	request, err := cockpitRequest("GET", s.URL+"/api/v1/"+path, map[string]string{"Authorization": "Bearer " + s.Token}, nil)
	if err != nil {
		return gjson.Result{}, err
	}
	// Solidtime rejects any Host outside TRUSTED_HOSTS, and Cloudflare blocks API calls on the public address
	request.Host = s.Host
	return cockpitFetch(request)
}

// Runs inside the hours fetch so a hung Solidtime can't delay the other sources. The time zone it
// finds decides what "today" means for them from the next update on.
func (widget *cockpitWidget) lookupSolidtime() {
	if widget.Solidtime.URL == "" || widget.lookups.solidOrg != "" {
		return
	}
	memberships, err := widget.solidtimeRequest("users/me/memberships")
	if err != nil {
		slog.Error("Cockpit Solidtime lookup failed", "error", cockpitErrorText(err))
		return
	}
	me, err := widget.solidtimeRequest("users/me")
	if err != nil {
		slog.Error("Cockpit Solidtime lookup failed", "error", cockpitErrorText(err))
		return
	}
	// A personal org can come first, the one Dor runs is where the hours are
	org := memberships.Get(`data.#(role=="owner").organization.id`).String()
	if org == "" {
		org = memberships.Get("data.0.organization.id").String()
	}
	widget.lookups.solidOrg = org
	if zone, err := time.LoadLocation(me.Get("data.timezone").String()); err == nil {
		widget.lookups.zone = zone
	}
	widget.lookups.weekStart = time.Monday
	for day := time.Sunday; day <= time.Saturday; day++ {
		if strings.EqualFold(day.String(), me.Get("data.week_start").String()) {
			widget.lookups.weekStart = day
		}
	}
}

func (widget *cockpitWidget) fetchHours(now time.Time) (cockpitHours, error) {
	if widget.Solidtime.URL == "" {
		return cockpitHours{}, nil
	}
	widget.lookupSolidtime()
	if widget.lookups.solidOrg == "" {
		return cockpitHours{}, errors.New("no answer")
	}
	daily, err := widget.solidtimeRequest("organizations/" + widget.lookups.solidOrg + "/charts/daily-tracked-hours")
	if err != nil {
		return cockpitHours{}, err
	}
	seconds := map[string]float64{}
	for _, day := range daily.Array() {
		seconds[day.Get("date").String()] = day.Get("duration").Float()
	}

	if widget.lookups.zone != nil {
		now = now.In(widget.lookups.zone)
	}
	today := startOfCockpitDay(now)
	first := today.AddDate(0, 0, -(int(today.Weekday())-int(widget.lookups.weekStart)+7)%7)
	hours := cockpitHours{Days: make([]cockpitDay, 7)}
	peak := 0.0
	for i := range hours.Days {
		date := first.AddDate(0, 0, i).Format("2006-01-02")
		value := seconds[date] / 3600
		hours.Week += value
		peak = max(peak, value)
		hours.Days[i] = cockpitDay{Date: date, Hours: value}
		if date == today.Format("2006-01-02") {
			hours.Today = value
		}
	}
	for i := range hours.Days {
		if peak > 0 {
			hours.Days[i].Height = max(5, int(hours.Days[i].Hours/peak*100))
		} else {
			hours.Days[i].Height = 5
		}
	}
	return hours, nil
}

// agenda covers today and tomorrow for any viewer: a device can be up to 14 hours
// off the server's zone, and an all-day event ends at midnight UTC, which is the evening
// in Toronto, so the list reaches a day back and the page picks its own two days.
func (widget *cockpitWidget) agenda(hub *calendarHub, now time.Time) []calendarEntry {
	var entries []calendarEntry
	// Working location and away labels are for the week view's day headers
	for _, entry := range hub.Entries(now.Add(-24*time.Hour), now.Add(62*time.Hour)) {
		if entry.Marker == "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

// Twelve Data allows 800 calls a day shared with the Markets page, so each symbol
// keeps its own clock and one failing provider can't make the others refetch.
func (widget *cockpitWidget) fetchQuotes(now time.Time) marketList {
	var quotes marketList
	if widget.quotesAt == nil {
		widget.quotesAt = map[string]time.Time{}
	}
	previous := func(symbol string) {
		for _, quote := range widget.Quotes {
			if quote.Symbol == symbol {
				quotes = append(quotes, quote)
			}
		}
	}
	for _, entry := range widget.Markets {
		if now.Sub(widget.quotesAt[entry.Symbol]) < cockpitQuotesEvery {
			previous(entry.Symbol)
			continue
		}
		widget.quotesAt[entry.Symbol] = now
		provider, err := getMarketProvider(entry.Provider)
		if err != nil {
			slog.Error("Cockpit market provider", "error", err)
			previous(entry.Symbol)
			continue
		}
		result, err := provider.FetchMarkets([]marketRequest{entry.marketRequest}, entry.APIKey)
		if err != nil {
			slog.Error("Cockpit market failed", "symbol", entry.Symbol, "error", cockpitErrorText(err))
			// Keep the last price rather than dropping the line
			previous(entry.Symbol)
			continue
		}
		quotes = append(quotes, result...)
	}
	return quotes
}

type siteLink struct {
	Title string `json:"t"`
	URL   string `json:"u"`
}

// siteLinksJSON lists the links of every bookmark, monitor and Home app once, so the
// Home search can offer them as you type
func siteLinksJSON(widgets map[uint64]widget) string {
	links := []siteLink{}
	add := func(title, url string) {
		if title == "" || !(strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://")) {
			return
		}
		if !slices.ContainsFunc(links, func(link siteLink) bool { return link.URL == url }) {
			links = append(links, siteLink{title, url})
		}
	}
	// Widget ids follow the config order, so the first title for a link wins every time
	for _, id := range slices.Sorted(maps.Keys(widgets)) {
		switch w := widgets[id].(type) {
		case *bookmarksWidget:
			for _, group := range w.Groups {
				for _, link := range group.Links {
					add(link.Title, link.URL)
				}
			}
		case *monitorWidget:
			for _, site := range w.Sites {
				add(site.Title, site.DefaultURL)
			}
		case *cockpitWidget:
			for _, app := range w.Apps {
				add(app.Title, app.URL)
			}
			for _, site := range w.Sites {
				add(site.Title, site.DefaultURL)
			}
		}
	}
	slices.SortFunc(links, func(a, b siteLink) int { return strings.Compare(a.URL, b.URL) })
	encoded, _ := json.Marshal(links)
	return string(encoded)
}

func (widget *cockpitWidget) SiteLinks() string {
	if widget.Providers == nil {
		return "[]"
	}
	return widget.Providers.siteLinks
}
