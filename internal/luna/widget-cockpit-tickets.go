package luna

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// One open ticket from Plane, Linear or Kaneo, before it is folded into a row
type cockpitTicket struct {
	cockpitItem
	Started bool
	Backlog bool
}

func cockpitTicketItem(key, title, state, url, due string) cockpitItem {
	state = strings.ToLower(state)
	return cockpitItem{Title: key + " " + title, Tag: state, Prefix: state, URL: url, Due: due}
}

// In progress first, then to do, each by due date with undated last; backlog only counts.
// A project with nothing to do or in progress has no row: there is nothing to open.
// Overdue tickets put the row in Needs you and take the big number.
func cockpitTicketRow(group, label string, tickets []cockpitTicket, now time.Time) *cockpitRow {
	var doing, todo []cockpitItem
	backlog, overdue := 0, 0
	nextDue, nextDate := -1, ""
	for _, ticket := range tickets {
		if ticket.Backlog {
			backlog++
			continue
		}
		item := ticket.cockpitItem
		if due, err := time.ParseInLocation("2006-01-02", item.Due, now.Location()); err == nil {
			days := cockpitDaysBetween(now, due)
			if days < 0 {
				overdue++
			} else if nextDue < 0 || days < nextDue {
				nextDue, nextDate = days, item.Due
			}
		} else {
			item.Due = ""
		}
		if ticket.Started {
			doing = append(doing, item)
		} else {
			todo = append(todo, item)
		}
	}
	if len(doing)+len(todo) == 0 {
		return nil
	}
	byDue := func(a, b cockpitItem) int {
		if (a.Due == "") != (b.Due == "") {
			if a.Due == "" {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Due, b.Due)
	}
	slices.SortStableFunc(doing, byDue)
	slices.SortStableFunc(todo, byDue)

	big, tone := len(doing), ""
	sub := fmt.Sprintf("%d in progress, %d to do", len(doing), len(todo))
	if overdue > 0 {
		big, tone = overdue, "warn"
		sub = fmt.Sprintf("%d overdue, %s", overdue, sub)
	}
	return &cockpitRow{
		Kind: "iss", Group: group, Tone: tone, Big: strconv.Itoa(big), Label: label, Sub: sub, Hint: "See issues",
		Note: "next", Noted: nextDate,
		Items: append(doing, todo...),
		Stack: []cockpitSegment{
			{Flex: float64(len(doing)), Color: "positive", Opacity: 1},
			{Flex: float64(len(todo)), Color: "primary", Opacity: 1},
			{Flex: float64(backlog), Color: "faint", Opacity: 1},
		},
	}
}

// Dor's issues plus unassigned ones: a client workspace often leaves its tickets unassigned
const cockpitLinearQuery = `query($after: String) { issues(first: 100, after: $after, orderBy: updatedAt, filter: {state: {type: {nin: ["completed", "canceled"]}},
  or: [{assignee: {null: true}}, {assignee: {isMe: {eq: true}}}]}) {
  nodes { identifier title url dueDate state { name type } team { key name } } pageInfo { hasNextPage endCursor } } }`

// Up to 500 open issues; past that the rows say older ones are missing
const cockpitLinearMaxPages = 5

var cockpitLinearURL = "https://api.linear.app/graphql"

func (widget *cockpitWidget) fetchLinear(now time.Time) ([]cockpitRow, error) {
	var nodes []gjson.Result
	variables := map[string]any{}
	more, err := false, error(nil)
	for page := 0; page < cockpitLinearMaxPages; page++ {
		var data gjson.Result
		if data, err = cockpitLinearPage(widget.Linear.Token, variables); err != nil {
			// Keep the pages already in hand rather than blank the rows
			more = page > 0
			break
		}
		nodes = append(nodes, data.Get("data.issues.nodes").Array()...)
		cursor := data.Get("data.issues.pageInfo.endCursor").String()
		more = data.Get("data.issues.pageInfo.hasNextPage").Bool() && cursor != ""
		if !more {
			break
		}
		variables["after"] = cursor
	}
	rows := cockpitLinearRows(nodes, now)
	if more {
		for i := range rows {
			rows[i].Sub += ", older issues not shown"
		}
	}
	return rows, err
}

func cockpitLinearPage(token string, variables map[string]any) (gjson.Result, error) {
	request, err := cockpitRequest("POST", cockpitLinearURL, map[string]string{"Authorization": token}, map[string]any{"query": cockpitLinearQuery, "variables": variables})
	if err != nil {
		return gjson.Result{}, err
	}
	data, err := cockpitFetch(request)
	if err != nil {
		return gjson.Result{}, err
	}
	if message := data.Get("errors.0.message").String(); message != "" {
		return gjson.Result{}, fmt.Errorf("Linear: %s", message)
	}
	return data, nil
}

// One row per Linear team
func cockpitLinearRows(nodes []gjson.Result, now time.Time) []cockpitRow {
	var teams []string
	names := map[string]string{}
	tickets := map[string][]cockpitTicket{}
	for _, issue := range nodes {
		team := issue.Get("team.key").String()
		if _, seen := names[team]; !seen {
			teams = append(teams, team)
			names[team] = issue.Get("team.name").String()
		}
		kind := issue.Get("state.type").String()
		tickets[team] = append(tickets[team], cockpitTicket{
			cockpitItem: cockpitTicketItem(issue.Get("identifier").String(), issue.Get("title").String(), issue.Get("state.name").String(), issue.Get("url").String(), issue.Get("dueDate").String()),
			Started:     kind == "started",
			Backlog:     kind == "backlog",
		})
	}
	var rows []cockpitRow
	for _, team := range teams {
		if row := cockpitTicketRow("lin-"+team, names[team], tickets[team], now); row != nil {
			rows = append(rows, *row)
		}
	}
	return rows
}

// Projects load side by side, at most four at a time, so one slow project does not hold up the rest
func (widget *cockpitWidget) fetchKaneo(now time.Time) ([]cockpitRow, error) {
	k := widget.Kaneo
	fetch := func(project string) (*cockpitRow, error) {
		request, err := cockpitRequest("GET", k.URL+"/api/task/tasks/"+url.PathEscape(project), map[string]string{"Authorization": "Bearer " + k.Token}, nil)
		if err != nil {
			return nil, err
		}
		data, err := cockpitFetch(request)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", project, err)
		}
		return cockpitKaneoRow(data, k.URL, now), nil
	}
	results, errs, err := workerPoolDo(newJob(fetch, k.Projects).withWorkers(4))
	if err != nil {
		return nil, err
	}
	var rows []cockpitRow
	for _, row := range results {
		if row != nil {
			rows = append(rows, *row)
		}
	}
	return rows, errors.Join(errs...)
}

// Kaneo returns a project with its board columns; a final column means done, planned tasks are the backlog
func cockpitKaneoRow(data gjson.Result, base string, now time.Time) *cockpitRow {
	// The API wraps the project in {"data": ..., "pagination": ...}; the frontend bundle it was first read from did not
	if inner := data.Get("data"); inner.IsObject() {
		data = inner
	}
	slug := data.Get("slug").String()
	link := fmt.Sprintf("%s/dashboard/workspace/%s/project/%s/task/", base, data.Get("workspaceId").String(), data.Get("id").String())
	ticket := func(task gjson.Result, state string) cockpitTicket {
		due := task.Get("dueDate").String()
		if len(due) > 10 {
			due = due[:10]
		}
		key := slug + "-" + task.Get("number").String()
		return cockpitTicket{cockpitItem: cockpitTicketItem(key, task.Get("title").String(), state, link+task.Get("id").String(), due)}
	}
	var tickets []cockpitTicket
	columns := data.Get("columns").Array()
	for i, column := range columns {
		if column.Get("isFinal").Bool() || column.Get("id").String() == "done" {
			continue
		}
		for _, task := range column.Get("tasks").Array() {
			t := ticket(task, column.Get("name").String())
			// Kaneo's default board runs to do, in progress, in review, done
			t.Started = i > 0
			tickets = append(tickets, t)
		}
	}
	for _, task := range data.Get("plannedTasks").Array() {
		t := ticket(task, "planned")
		t.Backlog = true
		tickets = append(tickets, t)
	}
	return cockpitTicketRow("kan-"+slug, data.Get("name").String(), tickets, now)
}
