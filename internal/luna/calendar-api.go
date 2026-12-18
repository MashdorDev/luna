package luna

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// The assistant reads every connected calendar through the hub, with the mail API's bearer token.
// The hub only holds calendarLookbackDays back and calendarHorizonDays ahead, so a range past
// that comes back short.

const calendarAPIMaxDays = 31

const calendarAPIDescriptionMax = 300

type calendarAPIEvent struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// RFC 3339 times, or plain dates for all-day events with an exclusive end
	Start    string `json:"start"`
	End      string `json:"end"`
	AllDay   bool   `json:"all_day"`
	Location string `json:"location,omitempty"`
	// The Meet, Zoom or Teams link: Google's conference link, else a link in the location or description
	Link string `json:"link,omitempty"`
	// Who set the meeting up, by name or else email; empty when it is one of Dor's own accounts
	Organizer string   `json:"organizer,omitempty"`
	Attendees []string `json:"attendees"`
	// The description as plain text, cut to calendarAPIDescriptionMax characters
	Description string `json:"description,omitempty"`
	// Calendar names and the Google accounts they are read through, one per copy of the meeting
	Calendars   []string `json:"calendars"`
	Accounts    []string `json:"accounts"`
	Response    string   `json:"response,omitempty"`
	Declined    bool     `json:"declined"`
	Transparent bool     `json:"transparent"`
	Tentative   bool     `json:"tentative,omitempty"`
	Holiday     bool     `json:"holiday,omitempty"`
	Marker      string   `json:"marker,omitempty"`
	Task        bool     `json:"task,omitempty"`
}

func newCalendarAPIHandlerFromEnv(hub *calendarHub) http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	if token == "" || hub == nil {
		return nil
	}
	return newCalendarAPIHandler(token, hub)
}

func newCalendarRefreshHandlerFromEnv(hub *calendarHub) http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	if token == "" || hub == nil {
		return nil
	}
	return newCalendarRefreshHandler(token, hub, calendarRefreshTimeout)
}

const calendarRefreshTimeout = 20 * time.Second

// POST refetches the calendars now and answers once they are in, with any feed errors
func newCalendarRefreshHandler(token string, hub *calendarHub, timeout time.Duration) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		if err := hub.Refresh(ctx); err != nil {
			http.Error(w, "calendar refresh timed out", http.StatusGatewayTimeout)
			return
		}
		errs := hub.Errors()
		if errs == nil {
			errs = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(struct {
			Errors []string `json:"errors"`
		}{errs})
	})
}

// GET ?from=YYYY-MM-DD&to=YYYY-MM-DD[&zone=Area/City] gives the events of those days, to included
func newCalendarAPIHandler(token string, hub *calendarHub) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		zone := hub.zone
		if name := query.Get("zone"); name != "" {
			loaded, err := time.LoadLocation(name)
			if err != nil {
				http.Error(w, "unknown zone", http.StatusBadRequest)
				return
			}
			zone = loaded
		}
		from, err := time.ParseInLocation(time.DateOnly, query.Get("from"), zone)
		if err != nil {
			http.Error(w, "from must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		to := from
		if raw := query.Get("to"); raw != "" {
			if to, err = time.ParseInLocation(time.DateOnly, raw, zone); err != nil {
				http.Error(w, "to must be YYYY-MM-DD", http.StatusBadRequest)
				return
			}
		}
		end := to.AddDate(0, 0, 1)
		if to.Before(from) || end.After(from.AddDate(0, 0, calendarAPIMaxDays)) {
			http.Error(w, "to must be from or later, at most 31 days in all", http.StatusBadRequest)
			return
		}
		events := []calendarAPIEvent{}
		var order []time.Time
		for _, event := range hub.Events(from, end) {
			// All-day events are dates in UTC; keep only those whose date falls in the range
			if event.AllDay && (!event.End.After(time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)) ||
				!event.Start.Before(time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC))) {
				continue
			}
			item := calendarAPIEvent{
				ID: event.uid, Title: event.Name, AllDay: event.AllDay, Location: event.Location, Link: event.Link,
				Description: truncateRunes(strings.TrimSpace(event.Notes), calendarAPIDescriptionMax),
				Attendees:   []string{}, Calendars: event.Calendars, Accounts: event.Accounts,
				Response: event.Response, Declined: event.Response == "declined", Transparent: event.Transparent,
				Tentative: event.Tentative, Holiday: event.Holiday, Marker: event.Marker, Task: event.Task,
				Start: event.Start.In(zone).Format(time.RFC3339), End: event.End.In(zone).Format(time.RFC3339),
			}
			if item.Accounts == nil {
				item.Accounts = []string{}
			}
			start := event.Start
			if event.AllDay {
				item.Start, item.End = event.Start.Format(time.DateOnly), event.End.Format(time.DateOnly)
				// Sorted by their own date's midnight, so they open the day in any zone
				start = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, zone)
			}
			// Guests other than Dor; his own answer is Response
			for _, attendee := range event.Attendees {
				dor := attendee.Self || slices.ContainsFunc(event.Accounts, func(account string) bool {
					return strings.EqualFold(account, attendee.Email)
				})
				if attendee.Organizer && !dor && item.Organizer == "" {
					item.Organizer = cmp.Or(attendee.Name, attendee.Email)
				}
				if attendee.Self || attendee.Organizer && dor {
					continue
				}
				if attendee.Name != "" {
					item.Attendees = append(item.Attendees, attendee.Name)
				} else if attendee.Email != "" {
					item.Attendees = append(item.Attendees, attendee.Email)
				}
			}
			events = append(events, item)
			order = append(order, start)
		}
		indexes := make([]int, len(events))
		for i := range indexes {
			indexes[i] = i
		}
		slices.SortStableFunc(indexes, func(a, b int) int { return order[a].Compare(order[b]) })
		sorted := make([]calendarAPIEvent, len(events))
		for i, index := range indexes {
			sorted[i] = events[index]
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(struct {
			Zone   string             `json:"zone"`
			Events []calendarAPIEvent `json:"events"`
		}{zone.String(), sorted})
	})
}
