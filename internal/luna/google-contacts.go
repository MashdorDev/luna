package luna

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
)

// Contacts lookup and Google Tasks for Sol, behind the mail API's bearer token. Each
// account's key must hold the scope; keys granted before 2026-12-17 do not.

const (
	googleContactsScope = "https://www.googleapis.com/auth/contacts"
	googleOtherScope    = "https://www.googleapis.com/auth/contacts.other.readonly"
	googleTasksScope    = "https://www.googleapis.com/auth/tasks"
	googleContactsMask  = "names,emailAddresses,phoneNumbers"
)

var (
	googlePeopleAPI = "https://people.googleapis.com/v1"
	googleTasksAPI  = "https://tasks.googleapis.com/tasks/v1"
	// Per account and endpoint: People API search answers from a cache that an empty query warms
	googlePeopleWarm sync.Map
)

// The account's key was granted without the scope a call needs
type googleReconnect string

func (what googleReconnect) Error() string {
	return fmt.Sprintf("this account's key has no %s access: Dor must reconnect this account in Luna", string(what))
}

type googleKey struct {
	email  string
	scopes []string
}

type googleTokens interface {
	googleKeys() ([]googleKey, error)
	scopedToken(ctx context.Context, email, scope string) (string, error)
}

type googleContact struct {
	Account string   `json:"account"`
	Name    string   `json:"name"`
	Emails  []string `json:"emails"`
	Phones  []string `json:"phones"`
}

// Returns nil, and the routes stay unmounted, without the API token or Google accounts
func newGoogleAssistantHandlerFromEnv(connect *calendarConnect) http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	if token == "" || connect == nil {
		return nil
	}
	return newGoogleAssistantHandler(token, connect)
}

func newGoogleAssistantHandler(token string, google googleTokens) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /api/contacts/search", mailAuth(token, googleContactsSearch(google)))
	mux.Handle("GET /api/tasks", mailAuth(token, googleTasksList(google)))
	mux.Handle("POST /api/tasks", mailAuth(token, googleTaskInsert(google)))
	mux.Handle("DELETE /api/tasks", mailAuth(token, googleTaskDelete(google)))
	return mux
}

// The keys to use: every account, or the one asked for. False when the answer was written.
func googleAccounts(w http.ResponseWriter, google googleTokens, account string) ([]googleKey, bool) {
	keys, err := google.googleKeys()
	if err != nil {
		slog.Error("Connected Google accounts could not be read", "error", err)
		http.Error(w, "connected accounts unreadable", http.StatusBadGateway)
		return nil, false
	}
	if account != "" {
		keys = slices.DeleteFunc(keys, func(key googleKey) bool { return !strings.EqualFold(key.email, account) })
		if len(keys) == 0 {
			http.Error(w, "no such account", http.StatusNotFound)
			return nil, false
		}
	}
	return keys, true
}

// One Google API call; Google's refusal comes back as a *gmailError
func googleCall(ctx context.Context, method, address, token string, body any) (gjson.Result, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return gjson.Result{}, err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return gjson.Result{}, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if method != "DELETE" {
		return gmailFetch(request)
	}
	response, err := cockpitHTTPClient.Do(request)
	if err != nil {
		return gjson.Result{}, err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode/100 != 2 {
		return gjson.Result{}, gmailErrorFrom(response, data)
	}
	return gjson.Result{}, nil
}

// What Sol is told when a call fails; a missing scope names the fix
func googleFailure(err error, what string) string {
	var missing googleReconnect
	if errors.As(err, &missing) {
		return missing.Error()
	}
	var failure *gmailError
	if errors.As(err, &failure) && failure.status == http.StatusForbidden &&
		(failure.reason == "insufficientPermissions" || failure.reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT" || failure.reason == "PERMISSION_DENIED") {
		return googleReconnect(what).Error()
	}
	if errors.As(err, &failure) {
		return "google refused: " + failure.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	return what + " failed"
}

func googleContactsSearch(google googleTokens) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		if query == "" {
			http.Error(w, "q is required", http.StatusBadRequest)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 {
			limit = 10
		}
		limit = min(limit, 30)
		keys, ok := googleAccounts(w, google, r.URL.Query().Get("account"))
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), mailSearchTimeout)
		defer cancel()
		found := make([][]googleContact, len(keys))
		failed := make([]error, len(keys))
		var wg sync.WaitGroup
		for i, key := range keys {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(ctx, mailAccountTimeout)
				defer cancel()
				found[i], failed[i] = googleSearchAccount(ctx, google, key, query, limit)
			}()
		}
		wg.Wait()

		response := struct {
			Results []googleContact    `json:"results"`
			Errors  []mailAccountError `json:"errors"`
		}{Results: []googleContact{}, Errors: []mailAccountError{}}
		for i, key := range keys {
			if failed[i] != nil {
				slog.Error("Contacts search failed", "account", key.email, "error", failed[i])
				response.Errors = append(response.Errors, mailAccountError{Account: key.email, Error: googleFailure(failed[i], "contacts")})
			}
		}
		// Round robin across accounts, so one account's hits never crowd out another's
		for rank := 0; len(response.Results) < limit; rank++ {
			added := false
			for i := range keys {
				if rank < len(found[i]) && len(response.Results) < limit {
					response.Results = append(response.Results, found[i][rank])
					added = true
				}
			}
			if !added {
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(response)
	}
}

// Saved contacts, then the people Dor has emailed who are not among them
func googleSearchAccount(ctx context.Context, google googleTokens, key googleKey, query string, limit int) ([]googleContact, error) {
	if !slices.Contains(key.scopes, googleContactsScope) {
		return nil, googleReconnect("contacts")
	}
	token, err := google.scopedToken(ctx, key.email, googleContactsScope)
	if err != nil {
		return nil, err
	}
	contacts, err := googlePeopleSearch(ctx, token, key.email, "people:searchContacts", query, limit)
	if err != nil || !slices.Contains(key.scopes, googleOtherScope) {
		return contacts, err
	}
	// The address may hold this scope under another app's key
	if token, err = google.scopedToken(ctx, key.email, googleOtherScope); err != nil {
		return contacts, err
	}
	others, err := googlePeopleSearch(ctx, token, key.email, "otherContacts:search", query, limit)
	for _, other := range others {
		if !slices.ContainsFunc(contacts, func(c googleContact) bool {
			return slices.ContainsFunc(other.Emails, func(e string) bool {
				return slices.ContainsFunc(c.Emails, func(f string) bool { return strings.EqualFold(e, f) })
			})
		}) {
			contacts = append(contacts, other)
		}
	}
	return contacts, err
}

func googlePeopleSearch(ctx context.Context, token, account, endpoint, query string, limit int) ([]googleContact, error) {
	get := func(query string, size int) (gjson.Result, error) {
		params := url.Values{"query": {query}, "readMask": {googleContactsMask}, "pageSize": {strconv.Itoa(size)}}
		return googleCall(ctx, "GET", googlePeopleAPI+"/"+endpoint+"?"+params.Encode(), token, nil)
	}
	warm := strings.ToLower(account) + " " + endpoint
	if _, done := googlePeopleWarm.Load(warm); !done {
		if _, err := get("", 1); err != nil {
			return nil, err
		}
		googlePeopleWarm.Store(warm, true)
	}
	data, err := get(query, limit)
	if err != nil {
		return nil, err
	}
	var contacts []googleContact
	for _, result := range data.Get("results").Array() {
		person := result.Get("person")
		contact := googleContact{Account: account, Name: person.Get("names.0.displayName").String(), Emails: []string{}, Phones: []string{}}
		for _, email := range person.Get("emailAddresses.#.value").Array() {
			contact.Emails = append(contact.Emails, email.String())
		}
		for _, phone := range person.Get("phoneNumbers.#.value").Array() {
			contact.Phones = append(contact.Phones, phone.String())
		}
		contacts = append(contacts, contact)
	}
	return contacts, nil
}
