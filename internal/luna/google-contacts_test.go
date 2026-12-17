package luna

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

type fakeGoogleTokens struct{ keys []googleKey }

func (f fakeGoogleTokens) googleKeys() ([]googleKey, error) { return slices.Clone(f.keys), nil }
func (f fakeGoogleTokens) scopedToken(context.Context, string, string) (string, error) {
	return "access-1", nil
}

func fakeGoogleAPI(t *testing.T, handler http.HandlerFunc) {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	people, tasks := googlePeopleAPI, googleTasksAPI
	googlePeopleAPI, googleTasksAPI = server.URL, server.URL
	googlePeopleWarm = sync.Map{}
	t.Cleanup(func() { googlePeopleAPI, googleTasksAPI = people, tasks })
}

func googleRequest(handler http.Handler, method, target, auth, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Authorization", auth)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestGoogleContactsSearch(t *testing.T) {
	var mu sync.Mutex
	queries := map[string][]string{}
	fakeGoogleAPI(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries[r.URL.Path] = append(queries[r.URL.Path], r.URL.Query().Get("query"))
		mu.Unlock()
		if r.URL.Query().Get("query") == "" {
			io.WriteString(w, `{}`)
			return
		}
		switch r.URL.Path {
		case "/people:searchContacts":
			io.WriteString(w, `{"results":[{"person":{"names":[{"displayName":"Idan Z"}],
				"emailAddresses":[{"value":"idan@x.org"}],"phoneNumbers":[{"value":"+1 555"}]}}]}`)
		case "/otherContacts:search":
			io.WriteString(w, `{"results":[{"person":{"emailAddresses":[{"value":"IDAN@x.org"}]}},
				{"person":{"names":[{"displayName":"Idan Work"}],"emailAddresses":[{"value":"idan@work.org"}]}}]}`)
		}
	})
	handler := newGoogleAssistantHandler("s3cret", fakeGoogleTokens{keys: []googleKey{
		{email: "dor@gmail.com", scopes: []string{googleContactsScope, googleOtherScope}},
		{email: "old@gmail.com", scopes: []string{calendarGmailFull}},
	}})

	if w := googleRequest(handler, "GET", "/api/contacts/search?q=idan", "Bearer wrong", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", w.Code)
	}
	if w := googleRequest(handler, "GET", "/api/contacts/search", "Bearer s3cret", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("missing q: %d", w.Code)
	}
	if w := googleRequest(handler, "GET", "/api/contacts/search?q=idan&account=nobody@x.org", "Bearer s3cret", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown account: %d", w.Code)
	}
	for range 2 {
		w := googleRequest(handler, "GET", "/api/contacts/search?q=idan", "Bearer s3cret", "")
		var got struct {
			Results []googleContact
			Errors  []mailAccountError
		}
		json.NewDecoder(w.Body).Decode(&got)
		if w.Code != http.StatusOK || len(got.Results) != 2 || got.Results[0].Name != "Idan Z" || got.Results[0].Phones[0] != "+1 555" || got.Results[1].Emails[0] != "idan@work.org" {
			t.Fatalf("results: %d %+v %+v", w.Code, got.Results, got.Errors)
		}
		if len(got.Errors) != 1 || got.Errors[0].Account != "old@gmail.com" || !strings.Contains(got.Errors[0].Error, "Dor must reconnect this account in Luna") {
			t.Fatalf("errors: %+v", got.Errors)
		}
	}
	// One warmup per endpoint, then the real query each time
	for _, path := range []string{"/people:searchContacts", "/otherContacts:search"} {
		if strings.Join(queries[path], ",") != ",idan,idan" {
			t.Errorf("%s queries: %q", path, queries[path])
		}
	}
}
