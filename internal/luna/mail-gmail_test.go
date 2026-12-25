package luna

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
			w.Write([]byte(`{"messages":[{"labelIds":["INBOX"]},{"labelIds":["SENT"],"snippet":"How about Mon at 11:00? It&#39;s free","internalDate":"1765900000000"},{"labelIds":["DRAFT"],"snippet":"unsent"}]}`))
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
		m1.Snippet != "Sam's note" || m1.BodyText != "Lunch Friday?" || m1.Date.Unix() != 1765965600 || m1.DorRepliedLast == nil || !*m1.DorRepliedLast ||
		m1.DorLastSnippet != "How about Mon at 11:00? It's free" || m1.DorLastDate == nil || m1.DorLastDate.UnixMilli() != 1765900000000 {
		t.Errorf("m1 %+v", m1)
	}
	if m2.Unread || m2.BodyText != "See you" || m2.DorRepliedLast != nil || m2.DorLastSnippet != "" || m2.DorLastDate != nil {
		t.Errorf("m2 %+v", m2)
	}

	// By id, under another account so nothing comes from the search's cache
	byID := &gmailSearcher{account: "byid@x.org", token: searcher.token}
	if got, err := byID.message(t.Context(), "m1"); err != nil || got.Subject != m1.Subject || got.BodyText != m1.BodyText ||
		!got.Unread || got.DorRepliedLast == nil || !*got.DorRepliedLast || got.DorLastSnippet != m1.DorLastSnippet {
		t.Errorf("by id %+v %v", got, err)
	}
	if _, err := byID.message(t.Context(), "gone"); !errors.Is(err, errMailNotFound) {
		t.Errorf("unknown id: %v", err)
	}

	searcher.token = func(ctx context.Context) (string, error) { return "expired", nil }
	if _, err := searcher.search(t.Context(), mailQuery{raw: "x", limit: 5}); err == nil {
		t.Error("refused token gave no error")
	}
	byID.token = searcher.token
	if _, err := byID.message(t.Context(), "m9"); err == nil || errors.Is(err, errMailNotFound) {
		t.Errorf("refused token by id: %v", err)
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

func TestGmailSearcherRateLimit(t *testing.T) {
	mailGmailBackoff = time.Millisecond
	defer func() { mailGmailBackoff = time.Second }()
	var lists atomic.Int32
	reason := "userRateLimitExceeded"
	gmail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/messages" && lists.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":403,"message":"User-rate limit exceeded.","errors":[{"reason":"` + reason + `"}]}}`))
			return
		}
		w.Write([]byte(`{"messages":[]}`))
	}))
	defer gmail.Close()
	mailGmailAPI = gmail.URL
	defer func() { mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me" }()
	searcher := &gmailSearcher{account: "rate@x.org", token: func(ctx context.Context) (string, error) { return "access", nil }}

	// A rate-limit 403 is retried once and the search goes through
	if _, err := searcher.search(t.Context(), mailQuery{raw: "x", limit: 5}); err != nil || lists.Load() != 2 {
		t.Fatalf("rate limit: %v after %d lists", err, lists.Load())
	}

	// Any other 403 fails at once, with Google's reason and message in the error
	lists.Store(0)
	reason = "insufficientPermissions"
	_, err := searcher.search(t.Context(), mailQuery{raw: "x", limit: 5})
	if err == nil || lists.Load() != 1 || !strings.Contains(err.Error(), "HTTP 403 insufficientPermissions: User-rate limit exceeded.") {
		t.Fatalf("other 403: %v after %d lists", err, lists.Load())
	}
}

func TestGmailSearcherSharesAccountSlots(t *testing.T) {
	var inFlight, peak atomic.Int32
	gmail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := inFlight.Add(1)
		defer inFlight.Add(-1)
		for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		if r.URL.Path == "/messages" {
			var items []string
			for i := range 10 {
				items = append(items, fmt.Sprintf(`{"id":"m%d","threadId":"t%d"}`, i, i))
			}
			w.Write([]byte(`{"messages":[` + strings.Join(items, ",") + `]}`))
			return
		}
		w.Write([]byte(`{"id":"m","threadId":"t","messages":[]}`))
	}))
	defer gmail.Close()
	mailGmailAPI = gmail.URL
	defer func() { mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me" }()

	// Two searches on one account at once still keep to the account's cap
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			searcher := &gmailSearcher{account: "Busy@x.org", token: func(ctx context.Context) (string, error) { return "access", nil }}
			if _, err := searcher.search(t.Context(), mailQuery{raw: "x", limit: 10}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > mailGmailParallel {
		t.Errorf("%d calls in flight, cap is %d", peak.Load(), mailGmailParallel)
	}
}

func TestGmailSearcherCachesReads(t *testing.T) {
	mailGmailMessages, mailGmailThreads = newGmailCache[mailMessage](), newGmailCache[gmailThread]()
	var calls atomic.Int32
	gmail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/messages":
			w.Write([]byte(`{"messages":[{"id":"c1","threadId":"ct1"},{"id":"c2","threadId":"ct1"}]}`))
		case "/threads/ct1":
			// c1 was read in Gmail after its message read was cached
			w.Write([]byte(`{"messages":[{"id":"c1","labelIds":["INBOX"]},{"id":"c2","labelIds":["UNREAD","SENT"]}]}`))
		default:
			w.Write([]byte(`{"id":"` + strings.TrimPrefix(r.URL.Path, "/messages/") + `","threadId":"ct1","labelIds":["UNREAD"]}`))
		}
	}))
	defer gmail.Close()
	mailGmailAPI = gmail.URL
	defer func() { mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me" }()

	search := func(account string) []mailMessage {
		searcher := &gmailSearcher{account: account, token: func(ctx context.Context) (string, error) { return "access", nil }}
		got, err := searcher.search(t.Context(), mailQuery{raw: "x", limit: 5})
		if err != nil || len(got) != 2 || got[0].Unread || !got[1].Unread || got[1].ID != "c2" || got[1].DorRepliedLast == nil || !*got[1].DorRepliedLast {
			t.Fatalf("got %+v %v", got, err)
		}
		return got
	}
	// List, two message reads, one thread read; then a repeat costs only the list
	search("cache@x.org")
	if calls.Load() != 4 {
		t.Fatalf("first search made %d calls", calls.Load())
	}
	search("Cache@x.org")
	if calls.Load() != 5 {
		t.Fatalf("repeat search made %d calls", calls.Load()-4)
	}
	// Another account sharing the ids reads its own copies
	search("other@x.org")
	if calls.Load() != 9 {
		t.Fatalf("other account made %d calls", calls.Load()-5)
	}
}

func TestCalendarConnectMailSourcesModify(t *testing.T) {
	config := &calendarConnectConfig{Redirect: "http://luna.test/cb", Key: "a long random test key", Store: filepath.Join(t.TempDir(), "accounts.enc"),
		Apps: []calendarConnectApp{{ClientID: "web-id", ClientSecret: "s"}, {ClientID: "desktop-id", ClientSecret: "s"}}}
	connect, err := newCalendarConnect(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = connect.save(calendarStore{Accounts: []calendarAccount{
		{Email: "old@x.org", ClientID: "web-id", Scopes: []string{calendarGmailRead, calendarGmailSend}},
		{Email: "new@x.org", ClientID: "web-id", Scopes: []string{calendarGmailFull}},
	}}); err != nil {
		t.Fatal(err)
	}
	sources, _, err := connect.mailSources()
	if err != nil || len(sources) != 2 || sources[0].searcher.(*gmailSearcher).modify || !sources[1].searcher.(*gmailSearcher).modify {
		t.Fatalf("sources %+v %v", sources, err)
	}
}
