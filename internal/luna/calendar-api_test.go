package luna

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func calendarAPITestHub(t *testing.T) *calendarHub {
	zone, err := time.LoadLocation("America/Vancouver")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, zone) }
	hub := &calendarHub{zone: zone,
		feeds: []calendarFeed{{Name: "Dor"}, {Name: "Lost Tribe"}, {Name: "Old", removed: true}},
		states: []calendarFeedState{
			{events: []calendarEvent{
				{Name: "Standup", Start: at(18, 10), End: at(18, 11), Calendars: []string{"Dor"}, Accounts: []string{"dor@gmail.example"}, uid: "a1", Response: "accepted",
					Attendees: []calendarAttendee{{Name: "Ana", Email: "ana@x.example"}, {Email: "dor@gmail.example", Self: true}, {Email: "bo@x.example"}}},
				{Name: "GDC deadline", AllDay: true, Start: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), Calendars: []string{"Dor"}, Accounts: []string{"dor@gmail.example"}, uid: "a2"},
				{Name: "Tomorrow all day", AllDay: true, Start: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), Calendars: []string{"Dor"}, Accounts: []string{"dor@gmail.example"}, uid: "a3"},
				{Name: "Next week", Start: at(25, 9), End: at(25, 10), Calendars: []string{"Dor"}, Accounts: []string{"dor@gmail.example"}, uid: "a4"},
			}},
			{events: []calendarEvent{
				{Name: "Standup", Start: at(18, 10), End: at(18, 11), Calendars: []string{"Lost Tribe"}, Accounts: []string{"dor@losttribe.example"}, uid: "a1"},
				{Name: "Sync", Start: at(18, 14), End: at(18, 15), Calendars: []string{"Lost Tribe"}, Accounts: []string{"dor@losttribe.example"}, uid: "b1", Transparent: true, Location: "Room 4"},
				{Name: "Weekly", Start: at(18, 9), End: at(18, 10), Calendars: []string{"Lost Tribe"}, Accounts: []string{"dor@losttribe.example"}, uid: "b2",
					Link: "https://meet.google.com/abc-defg-hij", Notes: strings.Repeat("Agenda ", 60),
					Attendees: []calendarAttendee{{Email: "pete@losttribe.example", Organizer: true}, {Email: "gus@losttribe.example"}}},
				{Name: "Dor's call", Start: at(18, 16), End: at(18, 17), Calendars: []string{"Lost Tribe"}, Accounts: []string{"dor@losttribe.example"}, uid: "b3",
					Attendees: []calendarAttendee{{Email: "Dor@LostTribe.example", Organizer: true}, {Name: "Or", Email: "or@losttribe.example"}}},
			}},
			{events: []calendarEvent{{Name: "Gone", Start: at(18, 12), End: at(18, 13), Calendars: []string{"Old"}, uid: "c1"}}},
		},
	}
	return hub
}

func TestCalendarAPIEvents(t *testing.T) {
	hub := calendarAPITestHub(t)
	handler := newCalendarAPIHandler("secret", hub)
	w := googleRequest(handler, "GET", "/api/calendar/events?from=2026-12-18&to=2026-12-18", "Bearer secret", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var body struct {
		Zone   string             `json:"zone"`
		Events []calendarAPIEvent `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Zone != "America/Vancouver" {
		t.Errorf("zone %q", body.Zone)
	}
	var titles []string
	for _, event := range body.Events {
		titles = append(titles, event.Title)
	}
	if len(body.Events) != 5 || titles[0] != "GDC deadline" || titles[1] != "Weekly" || titles[2] != "Standup" || titles[3] != "Sync" || titles[4] != "Dor's call" {
		t.Fatalf("events %v", titles)
	}
	allDay, weekly, standup, sync, own := body.Events[0], body.Events[1], body.Events[2], body.Events[3], body.Events[4]
	if weekly.Link != "https://meet.google.com/abc-defg-hij" || weekly.Organizer != "pete@losttribe.example" || len([]rune(weekly.Description)) != calendarAPIDescriptionMax ||
		len(weekly.Attendees) != 2 || weekly.Attendees[0] != "pete@losttribe.example" {
		t.Errorf("weekly %+v", weekly)
	}
	// Dor organized it from another of his accounts: no organizer, and not listed as a guest
	if own.Organizer != "" || len(own.Attendees) != 1 || own.Attendees[0] != "Or" {
		t.Errorf("own %+v", own)
	}
	if standup.Organizer != "" || standup.Link != "" || standup.Description != "" {
		t.Errorf("standup details %+v", standup)
	}
	if !allDay.AllDay || allDay.Start != "2026-12-18" || allDay.End != "2026-12-19" {
		t.Errorf("all-day %+v", allDay)
	}
	if standup.ID != "a1" || standup.Start != time.Date(2026, 12, 18, 10, 0, 0, 0, hub.zone).Format(time.RFC3339) || standup.Response != "accepted" || standup.Declined {
		t.Errorf("standup %+v", standup)
	}
	if len(standup.Attendees) != 2 || standup.Attendees[0] != "Ana" || standup.Attendees[1] != "bo@x.example" {
		t.Errorf("attendees %v", standup.Attendees)
	}
	if len(standup.Accounts) != 2 || standup.Accounts[0] != "dor@gmail.example" || standup.Accounts[1] != "dor@losttribe.example" {
		t.Errorf("accounts %v", standup.Accounts)
	}
	if !sync.Transparent || sync.Location != "Room 4" || len(sync.Accounts) != 1 || sync.Calendars[0] != "Lost Tribe" {
		t.Errorf("sync %+v", sync)
	}
}

func TestCalendarAPIZoneMovesTheDay(t *testing.T) {
	handler := newCalendarAPIHandler("secret", calendarAPITestHub(t))
	w := googleRequest(handler, "GET", "/api/calendar/events?from=2026-12-19&zone=Asia/Tokyo", "Bearer secret", "")
	var body struct {
		Events []calendarAPIEvent `json:"events"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	// The 9:00 to 16:00 Vancouver meetings fall on the next day in Tokyo
	if w.Code != http.StatusOK || len(body.Events) != 5 || body.Events[0].Title != "Tomorrow all day" || body.Events[2].Title != "Standup" || body.Events[2].Start[:11] != "2026-12-19T" {
		t.Fatalf("status %d events %+v", w.Code, body.Events)
	}
}

func TestCalendarAPIRefusals(t *testing.T) {
	handler := newCalendarAPIHandler("secret", calendarAPITestHub(t))
	cases := []struct {
		target, auth string
		want         int
	}{
		{"/api/calendar/events?from=2026-12-18", "", http.StatusUnauthorized},
		{"/api/calendar/events?from=2026-12-18", "Bearer wrong", http.StatusUnauthorized},
		{"/api/calendar/events?from=2026-13-01", "Bearer secret", http.StatusBadRequest},
		{"/api/calendar/events", "Bearer secret", http.StatusBadRequest},
		{"/api/calendar/events?from=2026-12-18&to=tomorrow", "Bearer secret", http.StatusBadRequest},
		{"/api/calendar/events?from=2026-12-18&to=2026-12-17", "Bearer secret", http.StatusBadRequest},
		{"/api/calendar/events?from=2026-12-01&to=2027-01-01", "Bearer secret", http.StatusBadRequest},
		{"/api/calendar/events?from=2026-12-01&to=2026-12-31", "Bearer secret", http.StatusOK},
		{"/api/calendar/events?from=2026-12-18&zone=Mars/Base", "Bearer secret", http.StatusBadRequest},
	}
	for _, c := range cases {
		if w := googleRequest(handler, "GET", c.target, c.auth, ""); w.Code != c.want {
			t.Errorf("%s with %q: status %d, want %d", c.target, c.auth, w.Code, c.want)
		}
	}
}

func TestCalendarRefreshFetchesBeforeTheCycle(t *testing.T) {
	var title atomic.Value
	title.Store("Weekly")
	var holidayHits atomic.Int32
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"events":[{"name":"` + title.Load().(string) + `","start":"2026-12-18T18:00:00+00:00","end":"2026-12-18T19:00:00+00:00"}]}`))
	}))
	defer feed.Close()
	holidays := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holidayHits.Add(1)
		w.Write([]byte(`{"events":[]}`))
	}))
	defer holidays.Close()
	hub, err := newCalendarHub(calendarConfig{Timezone: "America/Vancouver", Feeds: []calendarFeed{
		{Name: "Work", URL: feed.URL}, {Name: "Holidays", URL: holidays.URL, Holidays: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	hub.tick(time.Now())
	title.Store("ICBC appointment")
	handler := newCalendarRefreshHandler("secret", hub, 5*time.Second)
	for _, auth := range []string{"", "Bearer wrong"} {
		if w := googleRequest(handler, "POST", "/api/calendar/refresh", auth, ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("auth %q: status %d", auth, w.Code)
		}
	}
	if events := hub.Events(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)); events[0].Name != "Weekly" {
		t.Fatalf("refetched without a valid token: %+v", events)
	}
	w := googleRequest(handler, "POST", "/api/calendar/refresh", "Bearer secret", "")
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"errors":[]}` {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	events := hub.Events(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))
	if len(events) != 1 || events[0].Name != "ICBC appointment" {
		t.Fatalf("refresh did not refetch: %+v", events)
	}
	if hits := holidayHits.Load(); hits != 1 {
		t.Errorf("holiday feed fetched %d times, want only the first tick", hits)
	}
}

func TestCalendarRefreshTimesOut(t *testing.T) {
	release := make(chan struct{})
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Write([]byte(`{"events":[]}`))
	}))
	defer feed.Close()
	defer close(release)
	hub, err := newCalendarHub(calendarConfig{Feeds: []calendarFeed{{Name: "Work", URL: feed.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	w := googleRequest(newCalendarRefreshHandler("secret", hub, 50*time.Millisecond), "POST", "/api/calendar/refresh", "Bearer secret", "")
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

func TestCalendarRefreshReportsFeedErrors(t *testing.T) {
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer feed.Close()
	hub, err := newCalendarHub(calendarConfig{Feeds: []calendarFeed{{Name: "Work", URL: feed.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	w := googleRequest(newCalendarRefreshHandler("secret", hub, 5*time.Second), "POST", "/api/calendar/refresh", "Bearer secret", "")
	var body struct {
		Errors []string `json:"errors"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Errors) != 1 || !strings.Contains(body.Errors[0], "Work") {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

func TestCalendarRefreshWinsOverASlowerOlderFetch(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := "New"
		if calls.Add(1) == 1 {
			<-release
			name = "Old"
		}
		w.Write([]byte(`{"events":[{"name":"` + name + `","start":"2026-12-18T18:00:00+00:00","end":"2026-12-18T19:00:00+00:00"}]}`))
	}))
	defer feed.Close()
	hub, err := newCalendarHub(calendarConfig{Feeds: []calendarFeed{{Name: "Work", URL: feed.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	ticked := make(chan struct{})
	go func() {
		hub.tick(time.Now())
		close(ticked)
	}()
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := hub.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-ticked
	events := hub.Events(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))
	if len(events) != 1 || events[0].Name != "New" {
		t.Fatalf("the older fetch overwrote the refresh: %+v", events)
	}
}

// LUNA-16: a call without zone answers in the configured home zone, not the container's TZ
func TestCalendarAPIDefaultsToTheConfiguredZone(t *testing.T) {
	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Fatal(err)
	}
	local := time.Local
	time.Local = toronto
	defer func() { time.Local = local }()

	configured, err := newCalendarHub(calendarConfig{Timezone: "America/Vancouver"})
	if err != nil || configured.Zone() != "America/Vancouver" {
		t.Fatalf("configured hub zone %v, %v", configured, err)
	}
	if unset, err := newCalendarHub(calendarConfig{}); err != nil || unset.Zone() != "America/Toronto" {
		t.Fatalf("unset hub zone %v, %v", unset, err)
	}

	hub := calendarAPITestHub(t)
	hub.zone = configured.zone
	w := googleRequest(newCalendarAPIHandler("secret", hub), "GET", "/api/calendar/events?from=2026-12-18&to=2026-12-18", "Bearer secret", "")
	var body struct {
		Zone   string             `json:"zone"`
		Events []calendarAPIEvent `json:"events"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusOK || body.Zone != "America/Vancouver" || len(body.Events) == 0 {
		t.Fatalf("status %d body %+v", w.Code, body)
	}
	// Vancouver's offset comes from the tz database, which BC's permanent daylight time changes
	offset := time.Date(2026, 12, 18, 12, 0, 0, 0, configured.zone).Format("-07:00")
	for _, event := range body.Events {
		if !event.AllDay && !strings.HasSuffix(event.Start, offset) {
			t.Errorf("%s starts %s", event.Title, event.Start)
		}
	}
}
