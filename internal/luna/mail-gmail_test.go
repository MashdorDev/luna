package luna

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestGmailSearcher(t *testing.T) {
	b64 := func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }
	gmail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/messages":
			if r.URL.Query().Get("q") != "from:sam newer_than:7d" || r.URL.Query().Get("maxResults") != "5" {
				t.Errorf("list query %v", r.URL.Query())
			}
			w.Write([]byte(`{"messages":[{"id":"m1","threadId":"t1"},{"id":"m2","threadId":"t2"},{"id":"gone","threadId":"t1"}]}`))
		case "/messages/m1":
			if r.URL.Query().Get("format") != "full" {
				t.Errorf("format %q", r.URL.Query().Get("format"))
			}
			w.Write([]byte(`{"id":"m1","threadId":"t1","labelIds":["INBOX","UNREAD"],"internalDate":"1765965600000",
				"snippet":"Sam&#39;s note","payload":{"mimeType":"multipart/alternative","headers":[
				{"name":"From","value":"Sam <sam@x.org>"},{"name":"To","value":"dor@gmail.com"},{"name":"Subject","value":"Lunch"}],
				"parts":[{"mimeType":"text/html","filename":"","body":{"data":"` + b64("<p>Lunch <b>Friday</b>?</p>") + `"}},
				{"mimeType":"text/plain","filename":"","body":{"data":"` + b64("Lunch  Friday?\n\n") + `"}},
				{"mimeType":"text/plain","filename":"menu.txt","body":{"attachmentId":"a"}}]}}`))
		case "/messages/m2":
			w.Write([]byte(`{"id":"m2","threadId":"t2","labelIds":["SENT"],"internalDate":"1765879200000","snippet":"",
				"payload":{"mimeType":"text/html","headers":[{"name":"Subject","value":"Re: Plans"}],"body":{"data":"` + b64("<div>See you</div>") + `"}}}`))
		case "/threads/t1":
			if r.URL.Query().Get("format") != "minimal" {
				t.Errorf("thread format %q", r.URL.Query().Get("format"))
			}
			w.Write([]byte(`{"messages":[{"labelIds":["INBOX"]},{"labelIds":["SENT"]},{"labelIds":["DRAFT"]}]}`))
		default:
			// t2's thread read fails, which only leaves dor_replied_last out
			http.NotFound(w, r)
		}
	}))
	defer gmail.Close()
	mailGmailAPI = gmail.URL
	defer func() { mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me" }()

	searcher := &gmailSearcher{token: func(ctx context.Context) (string, error) { return "access", nil }}
	got, err := searcher.search(t.Context(), mailQuery{raw: "from:sam newer_than:7d", limit: 5})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v %v", got, err)
	}
	m1, m2 := got[0], got[1]
	if m1.ID != "m1" || m1.ThreadID != "t1" || !m1.Unread || m1.From != "Sam <sam@x.org>" || m1.To != "dor@gmail.com" || m1.Subject != "Lunch" ||
		m1.Snippet != "Sam's note" || m1.BodyText != "Lunch Friday?" || m1.Date.Unix() != 1765965600 || m1.DorRepliedLast == nil || !*m1.DorRepliedLast {
		t.Errorf("m1 %+v", m1)
	}
	if m2.Unread || m2.BodyText != "See you" || m2.DorRepliedLast != nil {
		t.Errorf("m2 %+v", m2)
	}

	searcher.token = func(ctx context.Context) (string, error) { return "expired", nil }
	if _, err := searcher.search(t.Context(), mailQuery{raw: "x", limit: 5}); err == nil {
		t.Error("refused token gave no error")
	}
}

func TestCalendarConnectMailSources(t *testing.T) {
	config := &calendarConnectConfig{Redirect: "http://luna.test/cb", Key: "a long random test key", Store: filepath.Join(t.TempDir(), "accounts.enc"),
		Apps: []calendarConnectApp{{ClientID: "web-id", ClientSecret: "s"}, {ClientID: "desktop-id", ClientSecret: "s"}}}
	connect, err := newCalendarConnect(config)
	if err != nil {
		t.Fatal(err)
	}
	mail := []string{calendarGmailRead, calendarGmailSend}
	if err = connect.save(calendarStore{Accounts: []calendarAccount{
		{Email: "dor@gmail.com", ClientID: "web-id", Scopes: mail},
		{Email: "old@x.org", ClientID: "web-id"},
		{Email: "Both@x.org", ClientID: "web-id"},
		{Email: "both@x.org", ClientID: "desktop-id", Scopes: mail},
		{Email: "orphan@x.org", ClientID: "gone-id", Scopes: mail},
	}}); err != nil {
		t.Fatal(err)
	}
	sources, skipped, err := connect.mailSources()
	if err != nil || len(sources) != 2 || sources[0].account != "dor@gmail.com" || sources[1].account != "Both@x.org" ||
		len(skipped) != 1 || skipped[0] != "old@x.org" {
		t.Fatalf("sources %+v skipped %v %v", sources, skipped, err)
	}
}
