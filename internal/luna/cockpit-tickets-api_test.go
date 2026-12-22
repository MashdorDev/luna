package luna

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCockpitTicketsHandler(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	plane := cockpitTicketRow("iss-LUNA", "Luna", []cockpitTicket{
		{cockpitItem: cockpitTicketItem("LUNA-1", "Late thing", "In Progress", "https://p/LUNA-1/", "2026-12-20"), Started: true},
		{cockpitItem: cockpitTicketItem("LUNA-2", "Next thing", "Todo", "https://p/LUNA-2/", "")},
	}, now)
	linear := cockpitTicketRow("lin-SPI", "Spiritune", []cockpitTicket{
		{cockpitItem: cockpitTicketItem("SPI-9", "Fix sign in", "Todo", "https://l/SPI-9", "2026-12-30")},
	}, now)
	cockpit := &cockpitWidget{}
	cockpit.Now = []cockpitRow{*plane, {Kind: "err", Group: "gt-x", Label: "errors"}}
	cockpit.Later = []cockpitRow{*linear}
	cockpit.Failures = []string{"GitHub: down", "Kaneo: timeout"}

	handler := newCockpitTicketsHandler("secret", []*cockpitWidget{cockpit})
	get := func(query, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/cockpit/tickets"+query, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := get("", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: got %d, want 401", rec.Code)
	}
	if rec := get("", "Bearer secret"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("before the first update: got %d, want 503", rec.Code)
	}
	cockpit.Updated = now
	if rec := get("?project="+strings.Repeat("x", 65), "Bearer secret"); rec.Code != http.StatusBadRequest {
		t.Fatalf("long project: got %d, want 400", rec.Code)
	}

	type response struct {
		Updated  string
		Projects []cockpitTicketsProject
		Errors   []string
	}
	decode := func(rec *httptest.ResponseRecorder) response {
		if rec.Code != http.StatusOK {
			t.Fatalf("got %d: %s", rec.Code, rec.Body)
		}
		var got response
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	all := decode(get("", "Bearer secret"))
	if len(all.Projects) != 2 || all.Updated != "2026-12-22T09:00:00Z" {
		t.Fatalf("all: %+v", all)
	}
	luna := all.Projects[0]
	if luna.Source != "plane" || luna.Project != "LUNA" || !luna.Overdue || len(luna.Tickets) != 2 {
		t.Fatalf("plane row: %+v", luna)
	}
	if first := luna.Tickets[0]; first.Key != "LUNA-1" || first.Title != "Late thing" || first.State != "in progress" || first.Due != "2026-12-20" {
		t.Fatalf("first ticket: %+v", first)
	}
	if len(all.Errors) != 1 || all.Errors[0] != "Kaneo: timeout" {
		t.Fatalf("errors: %v", all.Errors)
	}

	spi := decode(get("?project=spiritune", "Bearer secret"))
	if len(spi.Projects) != 1 || spi.Projects[0].Source != "linear" || spi.Projects[0].NextDue != "2026-12-30" {
		t.Fatalf("spiritune: %+v", spi)
	}
	if none := decode(get("?project=nope", "Bearer secret")); len(none.Projects) != 0 {
		t.Fatalf("no match: %+v", none)
	}
}
