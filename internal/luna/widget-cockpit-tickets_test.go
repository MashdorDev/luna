package luna

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestCockpitTicketRowOrdersAndCounts(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	row := cockpitTicketRow("iss-X", "X", []cockpitTicket{
		{cockpitItem: cockpitItem{Title: "undated todo"}},
		{cockpitItem: cockpitItem{Title: "late todo", Due: "2026-12-30"}},
		{cockpitItem: cockpitItem{Title: "soon todo", Due: "2026-12-23"}},
		{cockpitItem: cockpitItem{Title: "overdue doing", Due: "2026-12-01"}, Started: true},
		{cockpitItem: cockpitItem{Title: "parked"}, Backlog: true},
	}, now)
	if row == nil {
		t.Fatal("want a row")
	}
	var titles []string
	for _, item := range row.Items {
		titles = append(titles, item.Title)
	}
	want := []string{"overdue doing", "soon todo", "late todo", "undated todo"}
	if len(titles) != len(want) {
		t.Fatalf("got %v", titles)
	}
	for i := range want {
		if titles[i] != want[i] {
			t.Fatalf("got %v, want %v", titles, want)
		}
	}
	// Overdue takes the big number and moves the row to Needs you
	if row.Big != "1" || row.Tone != "warn" || row.Label != "X" || row.Sub != "1 overdue, 1 in progress, 3 to do" || row.Noted != "2026-12-23" || row.Stack[2].Flex != 1 {
		t.Fatalf("got big %s tone %q label %q sub %q next %s backlog %v", row.Big, row.Tone, row.Label, row.Sub, row.Noted, row.Stack[2].Flex)
	}
}

func TestCockpitTicketRowShowsInProgressWhenNothingIsOverdue(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	row := cockpitTicketRow("iss-X", "X", []cockpitTicket{
		{cockpitItem: cockpitItem{Title: "a"}, Started: true},
		{cockpitItem: cockpitItem{Title: "b", Due: "2026-12-21"}, Started: true},
		{cockpitItem: cockpitItem{Title: "c"}},
	}, now)
	if row == nil || row.Big != "2" || row.Tone != "" || row.Sub != "2 in progress, 1 to do" {
		t.Fatalf("got %+v", row)
	}
}

func TestCockpitTicketRowHidesProjectsWithNothingActive(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	if cockpitTicketRow("iss-Y", "Y", nil, now) != nil {
		t.Fatal("want no row for an empty project")
	}
	backlogOnly := []cockpitTicket{{cockpitItem: cockpitItem{Title: "parked", Due: "2026-01-01"}, Backlog: true}}
	if row := cockpitTicketRow("iss-Z", "Z", backlogOnly, now); row != nil {
		t.Fatalf("want no row for a backlog-only project, got %+v", row)
	}
}

func TestCockpitLinearRows(t *testing.T) {
	data := gjson.Parse(`{"data":{"issues":{"nodes":[
 {"identifier":"SPI-4","title":"Fix login","url":"https://linear.app/s/issue/SPI-4","dueDate":"2026-12-24","state":{"name":"In Progress","type":"started"},"team":{"key":"SPI","name":"Spiritune"}},
 {"identifier":"SPI-9","title":"Later","url":"u","dueDate":null,"state":{"name":"Backlog","type":"backlog"},"team":{"key":"SPI","name":"Spiritune"}},
 {"identifier":"OPS-1","title":"Rotate keys","url":"u2","state":{"name":"Todo","type":"unstarted"},"team":{"key":"OPS","name":"Ops"}}]}}}`)
	rows := cockpitLinearRows(data.Get("data.issues.nodes").Array(), time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	if len(rows) != 2 || rows[0].Group != "lin-SPI" || rows[1].Group != "lin-OPS" {
		t.Fatalf("got %+v", rows)
	}
	item := rows[0].Items[0]
	if rows[0].Big != "1" || item.Title != "SPI-4 Fix login" || item.Tag != "in progress" || item.URL != "https://linear.app/s/issue/SPI-4" || item.Due != "2026-12-24" {
		t.Fatalf("got %+v", rows[0])
	}
}

func TestCockpitKaneoRow(t *testing.T) {
	data := gjson.Parse(`{"id":"p1","slug":"DOR","name":"Dor's todos","workspaceId":"w1","columns":[
 {"id":"to-do","name":"To Do","isFinal":false,"tasks":[{"id":"t30","number":30,"title":"Re-record GIF","dueDate":"2026-12-28T00:00:00.000Z"}]},
 {"id":"in-progress","name":"In Progress","isFinal":false,"tasks":[{"id":"t29","number":29,"title":"Windows run"}]},
 {"id":"done","name":"Done","isFinal":true,"tasks":[{"id":"t1","number":1,"title":"Finished"}]}],
 "plannedTasks":[{"id":"t31","number":31,"title":"Mac install"}],"archivedTasks":[]}`)
	row := cockpitKaneoRow(data, "https://todos.test", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	if row == nil || row.Group != "kan-DOR" || row.Big != "1" || len(row.Items) != 2 {
		t.Fatalf("got %+v", row)
	}
	first, second := row.Items[0], row.Items[1]
	if first.Title != "DOR-29 Windows run" || first.Tag != "in progress" || first.URL != "https://todos.test/dashboard/workspace/w1/project/p1/task/t29" {
		t.Fatalf("got %+v", first)
	}
	if second.Due != "2026-12-28" || row.Stack[2].Flex != 1 {
		t.Fatalf("got %+v", row)
	}
	// The live API wraps the same project in a data envelope
	wrapped := gjson.Parse(`{"data":` + data.Raw + `,"pagination":{"total":4}}`)
	if again := cockpitKaneoRow(wrapped, "https://todos.test", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)); again == nil || again.Group != "kan-DOR" || len(again.Items) != 2 {
		t.Fatalf("wrapped: got %+v", again)
	}
}

// Serves Linear pages; every page but the last says there is more. last 0 never ends, last -n fails page n
func cockpitLinearServer(t *testing.T, last int, calls *int) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables map[string]string `json:"variables"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		*calls++
		if last < 0 && *calls == -last {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if want := fmt.Sprintf("c%d", *calls-1); *calls > 1 && body.Variables["after"] != want {
			t.Errorf("page %d: after %q, want %q", *calls, body.Variables["after"], want)
		}
		more := last <= 0 || *calls < last
		fmt.Fprintf(w, `{"data":{"issues":{"nodes":[{"identifier":"SPI-%d","title":"t","state":{"name":"Todo","type":"unstarted"},"team":{"key":"SPI","name":"Spiritune"}}],
 "pageInfo":{"hasNextPage":%t,"endCursor":"c%d"}}}}`, *calls, more, *calls)
	}))
	t.Cleanup(server.Close)
	old := cockpitLinearURL
	cockpitLinearURL = server.URL
	t.Cleanup(func() { cockpitLinearURL = old })
}

func TestCockpitLinearPages(t *testing.T) {
	calls := 0
	cockpitLinearServer(t, 3, &calls)
	widget := &cockpitWidget{}
	rows, err := widget.fetchLinear(time.Now())
	if err != nil || calls != 3 || len(rows) != 1 || len(rows[0].Items) != 3 || strings.Contains(rows[0].Sub, "not shown") {
		t.Fatalf("calls %d err %v rows %+v", calls, err, rows)
	}
}

func TestCockpitLinearStopsAtPageCap(t *testing.T) {
	calls := 0
	cockpitLinearServer(t, 0, &calls)
	widget := &cockpitWidget{}
	rows, err := widget.fetchLinear(time.Now())
	if err != nil || calls != cockpitLinearMaxPages || len(rows) != 1 || !strings.HasSuffix(rows[0].Sub, ", older issues not shown") {
		t.Fatalf("calls %d err %v rows %+v", calls, err, rows)
	}
}

func TestCockpitLinearKeepsPagesBeforeAFailure(t *testing.T) {
	calls := 0
	cockpitLinearServer(t, -3, &calls)
	widget := &cockpitWidget{}
	rows, err := widget.fetchLinear(time.Now())
	if err == nil || len(rows) != 1 || len(rows[0].Items) != 2 || !strings.HasSuffix(rows[0].Sub, ", older issues not shown") {
		t.Fatalf("err %v rows %+v", err, rows)
	}
}

func TestCockpitKaneoFetchesInParallel(t *testing.T) {
	var inFlight, peak atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
		slug := strings.TrimPrefix(r.URL.Path, "/api/task/tasks/")
		if slug == "BAD" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"id":"%s","slug":"%s","name":"%s","columns":[{"id":"to-do","name":"To Do","tasks":[{"id":"t1","number":1,"title":"x"}]}]}`, slug, slug, slug)
	}))
	defer server.Close()

	widget := &cockpitWidget{}
	widget.Kaneo.URL = server.URL
	widget.Kaneo.Projects = []string{"A", "B", "BAD", "C", "D", "E"}
	rows, err := widget.fetchKaneo(time.Now())
	if err == nil || !strings.HasPrefix(err.Error(), "BAD: ") {
		t.Fatalf("want the failing project's error, got %v", err)
	}
	var groups []string
	for _, row := range rows {
		groups = append(groups, row.Group)
	}
	if strings.Join(groups, ",") != "kan-A,kan-B,kan-C,kan-D,kan-E" {
		t.Fatalf("got %v", groups)
	}
	if p := peak.Load(); p < 2 || p > 4 {
		t.Fatalf("peak concurrency %d, want 2 to 4", p)
	}
}
