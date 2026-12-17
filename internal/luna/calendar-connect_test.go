package luna

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCalendarConnectStoreIsEncrypted(t *testing.T) {
	store := filepath.Join(t.TempDir(), "accounts.enc")
	connect, err := newCalendarConnect(&calendarConnectConfig{Redirect: "http://luna.test/cb", Key: "a long random test key", Store: store,
		Apps: []calendarConnectApp{{ClientID: "id", ClientSecret: "secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := calendarStore{Accounts: []calendarAccount{{Email: "a@x.org", ClientID: "id", Refresh: "refresh-token-value", Calendars: []calendarStored{{ID: "primary", Name: "A", Remind: true}}}}}
	if err := connect.save(want); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(store)
	if strings.Contains(string(raw), "refresh-token-value") || strings.Contains(string(raw), "a@x.org") {
		t.Fatal("store is readable without the key")
	}
	got, err := connect.load()
	if err != nil || len(got.Accounts) != 1 || got.Accounts[0].Refresh != "refresh-token-value" {
		t.Fatalf("got %+v, %v", got, err)
	}
	other, _ := newCalendarConnect(&calendarConnectConfig{Redirect: "http://luna.test/cb", Key: "a different key here", Store: store,
		Apps: []calendarConnectApp{{ClientID: "id", ClientSecret: "secret"}}})
	if _, err := other.load(); err == nil {
		t.Fatal("store opened with the wrong key")
	}
}

func TestCalendarConnectFlowAddsAndRemovesCalendars(t *testing.T) {
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			r.ParseForm()
			if r.Form.Get("code") != "the-code" || r.Form.Get("redirect_uri") != "http://luna.test/api/calendar/connect/callback" {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			w.Write([]byte(`{"access_token":"access","refresh_token":"new-refresh","expires_in":3600}`))
		case "/users/me/calendarList":
			w.Write([]byte(`{"items":[{"id":"team@group.calendar.google.com","summary":"Team"},{"id":"sam@x.org","summary":"sam@x.org","primary":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer google.Close()
	calendarGoogleTokenURL, calendarGoogleAPI = google.URL+"/token", google.URL
	defer func() {
		calendarGoogleTokenURL, calendarGoogleAPI = "https://oauth2.googleapis.com/token", "https://www.googleapis.com/calendar/v3"
	}()

	store := filepath.Join(t.TempDir(), "accounts.enc")
	hub, err := newCalendarHub(calendarConfig{
		Feeds: []calendarFeed{{Name: "Team", URL: "http://ical.test/team.ics"}},
		Connect: &calendarConnectConfig{Redirect: "http://luna.test/api/calendar/connect/callback", Key: "a long random test key", Store: store,
			Apps: []calendarConnectApp{{Label: "Google account", ClientID: "web-id", ClientSecret: "web-secret"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	app := &application{calendar: hub}
	do := func(method, target string, form url.Values, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
		var request *http.Request
		if form != nil {
			request = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			request = httptest.NewRequest(method, target, nil)
		}
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		if cookie != nil {
			request.AddCookie(cookie)
		}
		recorder := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(request.URL.Path, "/start"):
			app.handleCalendarConnectStart(recorder, request)
		case strings.HasSuffix(request.URL.Path, "/callback"):
			app.handleCalendarConnectCallback(recorder, request)
		case strings.HasSuffix(request.URL.Path, "/save"):
			app.handleCalendarConnectSave(recorder, request)
		case strings.HasSuffix(request.URL.Path, "/remove"):
			app.handleCalendarConnectRemove(recorder, request)
		}
		return recorder
	}

	for _, bad := range []string{"/%5Cevil.com", "/%09/evil.com", "/%2509/evil.com", "//evil.com"} {
		if got := app.backPath(bad); got != "/" {
			t.Fatalf("back path %q became %q", bad, got)
		}
	}
	// A full address (the Referer) keeps only its path, on Luna
	if got := app.backPath("https://elsewhere.test/calendar"); got != "/calendar" {
		t.Fatalf("own page refused: %q", got)
	}
	if code := do("POST", "http://luna.test/api/calendar/connect/start", url.Values{"app": {"0"}}, nil, "https://evil.test").Code; code != http.StatusForbidden {
		t.Fatalf("start from another site: %d", code)
	}
	start := do("POST", "http://luna.test/api/calendar/connect/start", url.Values{"app": {"0"}, "back": {"/calendar"}}, nil, "http://luna.test")
	location, _ := url.Parse(start.Header().Get("Location"))
	state := location.Query().Get("state")
	if start.Code != http.StatusSeeOther || state == "" || location.Query().Get("client_id") != "web-id" || !strings.Contains(location.Query().Get("scope"), "auth/calendar") {
		t.Fatalf("start: %d %s", start.Code, location)
	}
	cookie := start.Result().Cookies()[0]

	// Google's answer with the right state but no cookie is someone else's sign-in
	if body := do("GET", "http://luna.test/api/calendar/connect/callback?state="+state+"&code=the-code", nil, nil, "").Body.String(); !strings.Contains(body, "expired") {
		t.Fatalf("callback without the cookie was accepted: %.400s", do("GET", "http://luna.test/api/calendar/connect/callback?state="+state+"&code=the-code", nil, nil, "").Body.String())
	}
	picker := do("GET", "http://luna.test/api/calendar/connect/callback?state="+state+"&code=the-code", nil, cookie, "")
	body := picker.Body.String()
	if picker.Code != http.StatusOK || !strings.Contains(body, "sam@x.org") || strings.Index(body, `value="sam@x.org"`) > strings.Index(body, `value="Team"`) || !strings.Contains(body, "Tasks") {
		t.Fatalf("picker: %d\n%s", picker.Code, body)
	}

	// Pick the main calendar and Team (renamed off the config's "Team" automatically), with reminders on the first only
	saved := do("POST", "http://luna.test/api/calendar/connect/save", url.Values{
		"state": {state}, "pick-0": {"on"}, "name-0": {"Sam"}, "remind-0": {"on"}, "pick-1": {"on"}, "name-1": {"Team"},
	}, cookie, "http://luna.test")
	if saved.Code != http.StatusSeeOther || saved.Header().Get("Location") != "/calendar" {
		t.Fatalf("save: %d %s", saved.Code, saved.Body.String())
	}
	// A second click on the same sign-in adds nothing
	again2 := do("POST", "http://luna.test/api/calendar/connect/save", url.Values{"state": {state}, "pick-0": {"on"}}, cookie, "http://luna.test")
	if again2.Code != http.StatusOK || !strings.Contains(again2.Body.String(), "already saved") {
		t.Fatalf("double save: %d", again2.Code)
	}
	names := []string{}
	for _, info := range hub.Calendars() {
		names = append(names, info.Name)
	}
	if strings.Join(names, ",") != "Team,Sam,Team 2" {
		t.Fatalf("calendars %v", names)
	}
	feeds := hub.feedList()
	if feeds[1].Google.RefreshToken != "new-refresh" || feeds[1].Google.ClientSecret != "web-secret" || !*feeds[1].Remind || *feeds[2].Remind {
		t.Fatalf("feeds %+v %+v", feeds[1], feeds[2])
	}

	// A restart reads them back from the encrypted store
	again, err := newCalendarHub(calendarConfig{Connect: hub.connect.config})
	if err != nil || len(again.Calendars()) != 2 {
		t.Fatalf("after restart: %v %v", again.Calendars(), err)
	}

	removed := do("POST", "http://luna.test/api/calendar/connect/remove", url.Values{"account": {"sam@x.org"}, "calendar": {"team@group.calendar.google.com"}}, nil, "http://luna.test")
	if removed.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", removed.Code)
	}
	names = names[:0]
	for _, info := range hub.Calendars() {
		names = append(names, info.Name)
	}
	if strings.Join(names, ",") != "Team,Sam" {
		t.Fatalf("after remove %v", names)
	}
	left, _ := hub.connect.load()
	if len(left.Accounts) != 1 || len(left.Accounts[0].Calendars) != 1 {
		t.Fatalf("store after remove %+v", left)
	}
}

func TestCalendarReconnectReplacesTheKeyOnRunningFeeds(t *testing.T) {
	hub, err := newCalendarHub(calendarConfig{})
	if err != nil {
		t.Fatal(err)
	}
	hub.addFeeds([]calendarFeed{
		{Name: "A", connected: "a@x.org", Google: &calendarGoogle{ClientID: "web", ClientSecret: "s", RefreshToken: "old"}},
		{Name: "B", connected: "b@x.org", Google: &calendarGoogle{ClientID: "web", ClientSecret: "s", RefreshToken: "other"}},
	})
	hub.states[0].token = "stale-access"
	hub.replaceToken("a@x.org", "web", "new")
	feeds := hub.feedList()
	if feeds[0].Google.RefreshToken != "new" || hub.states[0].token != "" || feeds[1].Google.RefreshToken != "other" {
		t.Fatalf("got %q %q %q", feeds[0].Google.RefreshToken, hub.states[0].token, feeds[1].Google.RefreshToken)
	}
}

func TestSameOriginIgnoresThePortTheProxyDrops(t *testing.T) {
	request := httptest.NewRequest("POST", "http://10.0.0.200/api/calendar/respond", nil)
	request.Header.Set("Origin", "http://10.0.0.200:5088")
	if !sameOrigin(request) {
		t.Fatal("LAN page refused")
	}
	request.Header.Set("Origin", "http://10.0.0.200.evil.test")
	if sameOrigin(request) {
		t.Fatal("other host accepted")
	}
}

func TestCalendarReconnectAddsMailAndKeepsCalendars(t *testing.T) {
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				w.Write([]byte(`{"access_token":"fresh-` + r.Form.Get("refresh_token") + `","expires_in":3600}`))
				return
			}
			w.Write([]byte(`{"access_token":"access","refresh_token":"mail-refresh","scope":"https://www.googleapis.com/auth/calendar ` + calendarGmailFull + `"}`))
		case "/users/me/calendarList":
			w.Write([]byte(`{"items":[{"id":"sam@x.org","summary":"sam@x.org","primary":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer google.Close()
	calendarGoogleTokenURL, calendarGoogleAPI = google.URL+"/token", google.URL
	defer func() {
		calendarGoogleTokenURL, calendarGoogleAPI = "https://oauth2.googleapis.com/token", "https://www.googleapis.com/calendar/v3"
	}()

	config := &calendarConnectConfig{Redirect: "http://luna.test/api/calendar/connect/callback", Key: "a long random test key", Store: filepath.Join(t.TempDir(), "accounts.enc"),
		Apps: []calendarConnectApp{{Label: "Google account", ClientID: "web-id", ClientSecret: "web-secret"}}}
	seed, _ := newCalendarConnect(config)
	// Saved before mail was asked for, so it has no scopes
	if err := seed.save(calendarStore{Accounts: []calendarAccount{{Email: "sam@x.org", ClientID: "web-id", Refresh: "old-refresh", Calendars: []calendarStored{{ID: "sam@x.org", Name: "Sam", Remind: true}}}}}); err != nil {
		t.Fatal(err)
	}
	hub, err := newCalendarHub(calendarConfig{Connect: config})
	if err != nil {
		t.Fatal(err)
	}
	app := &application{calendar: hub}
	do := func(target string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequest("GET", target, nil)
		if form != nil {
			request = httptest.NewRequest("POST", target, strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.Header.Set("Origin", "http://luna.test")
		}
		if cookie != nil {
			request.AddCookie(cookie)
		}
		recorder := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(request.URL.Path, "/start"):
			app.handleCalendarConnectStart(recorder, request)
		case strings.HasSuffix(request.URL.Path, "/callback"):
			app.handleCalendarConnectCallback(recorder, request)
		case strings.HasSuffix(request.URL.Path, "/save"):
			app.handleCalendarConnectSave(recorder, request)
		default:
			app.handleCalendarConnect(recorder, request)
		}
		return recorder
	}

	if body := do("http://luna.test/api/calendar/connect", nil, nil).Body.String(); !strings.Contains(body, "No mail access") || !strings.Contains(body, ">Reconnect<") {
		t.Fatalf("old account not marked: %.600s", body)
	}
	token, mail, err := hub.connect.accessToken(t.Context(), "SAM@x.org")
	if err != nil || token != "fresh-old-refresh" || mail {
		t.Fatalf("old account token %q %v %v", token, mail, err)
	}

	start := do("http://luna.test/api/calendar/connect/start", url.Values{"app": {"0"}}, nil)
	location, _ := url.Parse(start.Header().Get("Location"))
	if scope := location.Query().Get("scope"); !strings.Contains(scope, calendarGmailFull) {
		t.Fatalf("scope %q", scope)
	}
	state, cookie := location.Query().Get("state"), start.Result().Cookies()[0]
	if body := do("http://luna.test/api/calendar/connect/callback?state="+state+"&code=c", nil, cookie).Body.String(); !strings.Contains(body, "already added") {
		t.Fatalf("picker: %.600s", body)
	}
	// Saving with nothing new picked only swaps the key
	if saved := do("http://luna.test/api/calendar/connect/save", url.Values{"state": {state}}, cookie); saved.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", saved.Code)
	}
	store, _ := hub.connect.load()
	if len(store.Accounts) != 1 || store.Accounts[0].Refresh != "mail-refresh" || len(store.Accounts[0].Calendars) != 1 || !store.Accounts[0].hasMail() {
		t.Fatalf("store after reconnect %+v", store)
	}
	if body := do("http://luna.test/api/calendar/connect", nil, nil).Body.String(); strings.Contains(body, "No mail access") {
		t.Fatal("reconnected account still marked")
	}
	token, mail, err = hub.connect.accessToken(t.Context(), "sam@x.org")
	if err != nil || token != "fresh-mail-refresh" || !mail {
		t.Fatalf("reconnected token %q %v %v", token, mail, err)
	}
	if _, _, err := hub.connect.accessToken(t.Context(), "nobody@x.org"); err == nil {
		t.Fatal("unknown account gave a token")
	}
}

func TestCalendarAccountMailScopes(t *testing.T) {
	for _, c := range []struct {
		scopes             []string
		hasMail, canModify bool
	}{
		{nil, false, false},
		{[]string{calendarGmailRead}, false, false},
		{[]string{calendarGmailRead, calendarGmailSend}, true, false},
		{[]string{calendarGmailModify}, true, true},
		{[]string{calendarGmailFull}, true, true},
	} {
		account := calendarAccount{Scopes: c.scopes}
		if account.hasMail() != c.hasMail || account.canModifyMail() != c.canModify {
			t.Errorf("%v: hasMail %v canModifyMail %v", c.scopes, account.hasMail(), account.canModifyMail())
		}
	}
}
