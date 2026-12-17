package luna

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestGoogleTasks(t *testing.T) {
	var inserted map[string]string
	deleted := ""
	fakeGoogleAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/lists/@default/tasks":
			if r.URL.Query().Get("showCompleted") != "false" {
				t.Errorf("showCompleted: %q", r.URL.RawQuery)
			}
			if r.URL.Query().Get("pageToken") == "" {
				io.WriteString(w, `{"items":[{"id":"t1","title":"Call","due":"2026-12-20T00:00:00.000Z","status":"needsAction"}],"nextPageToken":"p2"}`)
				return
			}
			io.WriteString(w, `{"items":[{"id":"t2","title":"Pay","notes":"rent","status":"needsAction"}]}`)
		case r.Method == "POST" && r.URL.Path == "/lists/@default/tasks":
			json.NewDecoder(r.Body).Decode(&inserted)
			io.WriteString(w, `{"id":"t3","title":"Buy milk","due":"2026-12-21T00:00:00.000Z","status":"needsAction"}`)
		case r.Method == "DELETE" && r.URL.Path == "/lists/@default/tasks/gone":
			http.Error(w, `{"error":{"code":404}}`, http.StatusNotFound)
		case r.Method == "DELETE" && r.URL.Path == "/lists/@default/tasks/t3":
			deleted = "t3"
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	handler := newGoogleAssistantHandler("s3cret", fakeGoogleTokens{keys: []googleKey{
		{email: "dor@gmail.com", scopes: []string{googleTasksScope}},
		{email: "old@gmail.com", scopes: []string{calendarGmailFull}},
	}})

	w := googleRequest(handler, "GET", "/api/tasks", "Bearer s3cret", "")
	var got struct {
		Results []googleTask
		Errors  []mailAccountError
	}
	json.NewDecoder(w.Body).Decode(&got)
	if w.Code != http.StatusOK || len(got.Results) != 2 || got.Results[0].Due != "2026-12-20" || got.Results[1].Notes != "rent" || got.Results[0].Account != "dor@gmail.com" {
		t.Fatalf("list: %d %+v", w.Code, got.Results)
	}
	if len(got.Errors) != 1 || !strings.Contains(got.Errors[0].Error, "reconnect") {
		t.Fatalf("list errors: %+v", got.Errors)
	}

	cases := map[string]int{
		`{"account":"dor@gmail.com"}`:                                http.StatusBadRequest,
		`{"account":"dor@gmail.com","title":"x","due":"20/12/2026"}`: http.StatusBadRequest,
		`{"title":"x"}`:                           http.StatusBadRequest,
		`{"account":"nobody@x.org","title":"x"}`:  http.StatusNotFound,
		`{"account":"old@gmail.com","title":"x"}`: http.StatusForbidden,
		`not json`: http.StatusBadRequest,
	}
	for body, code := range cases {
		if w := googleRequest(handler, "POST", "/api/tasks", "Bearer s3cret", body); w.Code != code {
			t.Errorf("%s: %d, want %d", body, w.Code, code)
		}
	}
	w = googleRequest(handler, "POST", "/api/tasks", "Bearer s3cret", `{"account":"DOR@gmail.com","title":" Buy milk ","due":"2026-12-21"}`)
	var task googleTask
	json.NewDecoder(w.Body).Decode(&task)
	if w.Code != http.StatusOK || task.ID != "t3" || task.Due != "2026-12-21" || inserted["title"] != "Buy milk" || inserted["due"] != "2026-12-21T00:00:00.000Z" {
		t.Fatalf("insert: %d %+v %v", w.Code, task, inserted)
	}
	if w := googleRequest(handler, "DELETE", "/api/tasks?account=dor@gmail.com&id=t3", "Bearer s3cret", ""); w.Code != http.StatusNoContent || deleted != "t3" {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := googleRequest(handler, "DELETE", "/api/tasks?account=dor@gmail.com&id=gone", "Bearer s3cret", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete gone: %d", w.Code)
	}
}
