package luna

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const googleTasksPages = 5

type googleTask struct {
	Account string `json:"account"`
	List    string `json:"list"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Notes   string `json:"notes"`
	// YYYY-MM-DD; Google Tasks keeps no time of day
	Due    string `json:"due"`
	Status string `json:"status"`
}

func googleTaskFrom(account, list string, data gjson.Result) googleTask {
	return googleTask{
		Account: account, List: list, ID: data.Get("id").String(), Title: data.Get("title").String(),
		Notes: data.Get("notes").String(), Due: truncateRunes(data.Get("due").String(), 10), Status: data.Get("status").String(),
	}
}

// The address as stored and a token for one named account with the tasks scope.
// False when the answer was written.
func googleTasksToken(w http.ResponseWriter, ctx context.Context, google googleTokens, account string) (string, string, bool) {
	if account == "" {
		http.Error(w, "account is required", http.StatusBadRequest)
		return "", "", false
	}
	keys, ok := googleAccounts(w, google, account)
	if !ok {
		return "", "", false
	}
	if !slices.Contains(keys[0].scopes, googleTasksScope) {
		http.Error(w, googleReconnect("tasks").Error(), http.StatusForbidden)
		return "", "", false
	}
	token, err := google.scopedToken(ctx, keys[0].email, googleTasksScope)
	if err != nil {
		slog.Error("Google sign-in failed", "account", account, "error", err)
		http.Error(w, "google sign-in failed", http.StatusBadGateway)
		return "", "", false
	}
	return keys[0].email, token, true
}

// GET ?account=&list=&show_completed= lists open tasks, or all of them, in every account
func googleTasksList(google googleTokens) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list := cmp.Or(r.URL.Query().Get("list"), "@default")
		completed := r.URL.Query().Get("show_completed") == "true"
		keys, ok := googleAccounts(w, google, r.URL.Query().Get("account"))
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), mailSearchTimeout)
		defer cancel()
		response := struct {
			Results []googleTask       `json:"results"`
			Errors  []mailAccountError `json:"errors"`
		}{Results: []googleTask{}, Errors: []mailAccountError{}}
		for _, key := range keys {
			tasks, err := googleListTasks(ctx, google, key, list, completed)
			if err != nil {
				slog.Error("Tasks list failed", "account", key.email, "error", err)
				response.Errors = append(response.Errors, mailAccountError{Account: key.email, Error: googleFailure(err, "tasks")})
			}
			response.Results = append(response.Results, tasks...)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(response)
	}
}

func googleListTasks(ctx context.Context, google googleTokens, key googleKey, list string, completed bool) ([]googleTask, error) {
	if !slices.Contains(key.scopes, googleTasksScope) {
		return nil, googleReconnect("tasks")
	}
	token, err := google.scopedToken(ctx, key.email, googleTasksScope)
	if err != nil {
		return nil, err
	}
	params := url.Values{"maxResults": {"100"}, "showCompleted": {"false"}}
	if completed {
		// Tasks completed in Google's apps are hidden as well as completed
		params.Set("showCompleted", "true")
		params.Set("showHidden", "true")
	}
	var tasks []googleTask
	for range googleTasksPages {
		data, err := googleCall(ctx, "GET", googleTasksAPI+"/lists/"+url.PathEscape(list)+"/tasks?"+params.Encode(), token, nil)
		if err != nil {
			return tasks, err
		}
		for _, item := range data.Get("items").Array() {
			tasks = append(tasks, googleTaskFrom(key.email, list, item))
		}
		next := data.Get("nextPageToken").String()
		if next == "" {
			break
		}
		params.Set("pageToken", next)
	}
	return tasks, nil
}

// POST {account, title, notes?, due? YYYY-MM-DD} adds a task to the default list
func googleTaskInsert(google googleTokens) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Account, Title, Notes, Due string }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "body must be JSON", http.StatusBadRequest)
			return
		}
		body := map[string]string{"title": strings.TrimSpace(req.Title)}
		if body["title"] == "" {
			http.Error(w, "title is required", http.StatusBadRequest)
			return
		}
		if req.Notes != "" {
			body["notes"] = req.Notes
		}
		if req.Due != "" {
			if _, err := time.Parse(time.DateOnly, req.Due); err != nil {
				http.Error(w, "due must be YYYY-MM-DD", http.StatusBadRequest)
				return
			}
			body["due"] = req.Due + "T00:00:00.000Z"
		}
		ctx, cancel := context.WithTimeout(r.Context(), mailAccountTimeout)
		defer cancel()
		email, token, ok := googleTasksToken(w, ctx, google, req.Account)
		if !ok {
			return
		}
		data, err := googleCall(ctx, "POST", googleTasksAPI+"/lists/@default/tasks", token, body)
		if err != nil {
			slog.Error("Task insert failed", "account", req.Account, "error", err)
			http.Error(w, googleFailure(err, "tasks"), http.StatusBadGateway)
			return
		}
		slog.Info("Task added", "account", req.Account)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(googleTaskFrom(email, "@default", data))
	}
}

// DELETE ?account=&id=&list= removes one task
func googleTaskDelete(google googleTokens) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, list := r.URL.Query().Get("id"), cmp.Or(r.URL.Query().Get("list"), "@default")
		if id == "" {
			http.Error(w, "id is required", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), mailAccountTimeout)
		defer cancel()
		account := r.URL.Query().Get("account")
		_, token, ok := googleTasksToken(w, ctx, google, account)
		if !ok {
			return
		}
		_, err := googleCall(ctx, "DELETE", googleTasksAPI+"/lists/"+url.PathEscape(list)+"/tasks/"+url.PathEscape(id), token, nil)
		// Already gone, such as on a retry after a timeout, is what was asked for
		var failure *gmailError
		if errors.As(err, &failure) && (failure.status == http.StatusNotFound || failure.status == http.StatusGone) {
			err = nil
		}
		if err != nil {
			slog.Error("Task delete failed", "account", account, "error", err)
			http.Error(w, googleFailure(err, "tasks"), http.StatusBadGateway)
			return
		}
		slog.Info("Task deleted", "account", account)
		w.WriteHeader(http.StatusNoContent)
	}
}
