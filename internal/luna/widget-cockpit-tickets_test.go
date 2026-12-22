package luna

import (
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
	if row.Big != "4" || row.Sub != "1 in progress, 1 overdue" || row.Noted != "2026-12-23" || row.Stack[2].Flex != 1 {
		t.Fatalf("got big %s sub %q next %s backlog %v", row.Big, row.Sub, row.Noted, row.Stack[2].Flex)
	}
	if cockpitTicketRow("iss-Y", "Y", nil, now) != nil {
		t.Fatal("want no row for an empty project")
	}
}

func TestCockpitLinearRows(t *testing.T) {
	data := gjson.Parse(`{"data":{"issues":{"nodes":[
 {"identifier":"SPI-4","title":"Fix login","url":"https://linear.app/s/issue/SPI-4","dueDate":"2026-12-24","state":{"name":"In Progress","type":"started"},"team":{"key":"SPI","name":"Spiritune"}},
 {"identifier":"SPI-9","title":"Later","url":"u","dueDate":null,"state":{"name":"Backlog","type":"backlog"},"team":{"key":"SPI","name":"Spiritune"}},
 {"identifier":"OPS-1","title":"Rotate keys","url":"u2","state":{"name":"Todo","type":"unstarted"},"team":{"key":"OPS","name":"Ops"}}]}}}`)
	rows := cockpitLinearRows(data, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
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
	if row == nil || row.Group != "kan-DOR" || row.Big != "2" || len(row.Items) != 2 {
		t.Fatalf("got %+v", row)
	}
	first, second := row.Items[0], row.Items[1]
	if first.Title != "DOR-29 Windows run" || first.Tag != "in progress" || first.URL != "https://todos.test/dashboard/workspace/w1/project/p1/task/t29" {
		t.Fatalf("got %+v", first)
	}
	if second.Due != "2026-12-28" || row.Stack[2].Flex != 1 {
		t.Fatalf("got %+v", row)
	}
}
