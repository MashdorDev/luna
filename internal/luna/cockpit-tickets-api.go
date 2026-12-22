package luna

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// The cockpit's ticket rows as JSON, so Sol's list_todos answers from what the homepage shows (LUNA-23)
type cockpitTicketsProject struct {
	Source  string                 `json:"source"`
	Project string                 `json:"project"`
	Name    string                 `json:"name"`
	Summary string                 `json:"summary"`
	Overdue bool                   `json:"overdue"`
	NextDue string                 `json:"next_due"`
	Tickets []cockpitTicketsTicket `json:"tickets"`
}

type cockpitTicketsTicket struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	State string `json:"state"`
	URL   string `json:"url"`
	Due   string `json:"due"`
}

var cockpitTicketSources = map[string]string{"iss-": "plane", "lin-": "linear", "kan-": "kaneo"}

func newCockpitTicketsHandlerFromEnv(widgets map[uint64]widget) http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	if token == "" {
		return nil
	}
	var cockpits []*cockpitWidget
	for _, w := range widgets {
		if cockpit, ok := w.(*cockpitWidget); ok {
			cockpits = append(cockpits, cockpit)
		}
	}
	if len(cockpits) == 0 {
		return nil
	}
	return newCockpitTicketsHandler(token, cockpits)
}

// GET ?project= narrows to rows whose identifier or name contains it, case ignored: "LUNA", "spiritune"
func newCockpitTicketsHandler(token string, cockpits []*cockpitWidget) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		want := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("project")))
		if len(want) > 64 {
			http.Error(w, "project is too long", http.StatusBadRequest)
			return
		}
		out := struct {
			Updated  string                  `json:"updated"`
			Projects []cockpitTicketsProject `json:"projects"`
			Errors   []string                `json:"errors"`
		}{Projects: []cockpitTicketsProject{}, Errors: []string{}}

		var updated time.Time
		for _, cockpit := range cockpits {
			cockpit.renderMu.Lock()
			if cockpit.Updated.After(updated) {
				updated = cockpit.Updated
			}
			for _, row := range slices.Concat(cockpit.Now, cockpit.Later) {
				if project, ok := cockpitTicketsFromRow(row); ok && cockpitTicketsMatch(project, want) {
					out.Projects = append(out.Projects, project)
				}
			}
			for _, failure := range cockpit.Failures {
				if strings.HasPrefix(failure, "Plane:") || strings.HasPrefix(failure, "Linear:") || strings.HasPrefix(failure, "Kaneo:") {
					out.Errors = append(out.Errors, failure)
				}
			}
			cockpit.renderMu.Unlock()
		}
		if updated.IsZero() {
			http.Error(w, "the cockpit has not loaded yet", http.StatusServiceUnavailable)
			return
		}
		out.Updated = updated.Format(time.RFC3339)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
}

func cockpitTicketsFromRow(row cockpitRow) (cockpitTicketsProject, bool) {
	if row.Kind != "iss" {
		return cockpitTicketsProject{}, false
	}
	for prefix, source := range cockpitTicketSources {
		ident, ok := strings.CutPrefix(row.Group, prefix)
		if !ok {
			continue
		}
		project := cockpitTicketsProject{
			Source: source, Project: ident, Name: row.Label, Summary: row.Sub,
			Overdue: row.Tone == "warn", NextDue: row.Noted, Tickets: []cockpitTicketsTicket{},
		}
		for _, item := range row.Items {
			// cockpitTicketItem joins the key and title with one space
			key, title, _ := strings.Cut(item.Title, " ")
			project.Tickets = append(project.Tickets, cockpitTicketsTicket{Key: key, Title: title, State: item.Tag, URL: item.URL, Due: item.Due})
		}
		return project, true
	}
	return cockpitTicketsProject{}, false
}

func cockpitTicketsMatch(project cockpitTicketsProject, want string) bool {
	return want == "" || strings.Contains(strings.ToLower(project.Project), want) || strings.Contains(strings.ToLower(project.Name), want)
}
