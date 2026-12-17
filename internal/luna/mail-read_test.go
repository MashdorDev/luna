package luna

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type fakeMailMarker struct {
	fakeMailSearcher
	ids  []string
	read bool
}

func (f *fakeMailMarker) markRead(_ context.Context, ids []string, read bool) []mailReadResult {
	f.ids, f.read = ids, read
	return mailReadAll(ids, nil)
}

type mailReadResponse struct {
	Results []mailReadResult `json:"results"`
}

func TestMailReadHandler(t *testing.T) {
	yahoo := &fakeMailMarker{}
	gmail := &gmailSearcher{account: "old@gmail.com", token: func(context.Context) (string, error) {
		t.Error("a key without modify access reached Google")
		return "", nil
	}}
	sources := []mailSource{{"dor@ymail.com", yahoo}, {"old@gmail.com", gmail}}
	handler := newMailReadHandler("s3cret", func() ([]mailSource, []string, error) {
		return slices.Clone(sources), []string{"nomail@x.org"}, nil
	})
	post := func(auth, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/mail/read", strings.NewReader(body))
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	if w := post("Bearer wrong", `{"account":"dor@ymail.com","ids":["INBOX:1"]}`); w.Code != http.StatusUnauthorized {
		t.Errorf("bad token: %d", w.Code)
	}
	tooMany, _ := json.Marshal(map[string]any{"account": "dor@ymail.com", "ids": make([]string, 101)})
	for body, want := range map[string]int{
		`not json`:                                http.StatusBadRequest,
		`{"ids":["INBOX:1"]}`:                     http.StatusBadRequest,
		`{"account":"dor@ymail.com"}`:             http.StatusBadRequest,
		`{"account":"dor@ymail.com","ids":[]}`:    http.StatusBadRequest,
		`{"account":"dor@ymail.com","ids":[""]}`:  http.StatusBadRequest,
		string(tooMany):                           http.StatusBadRequest,
		`{"account":"nobody@x.org","ids":["m1"]}`: http.StatusNotFound,
	} {
		if w := post("Bearer s3cret", body); w.Code != want {
			t.Errorf("%.60s: got %d, want %d", body, w.Code, want)
		}
	}

	// read defaults to true
	w := post("Bearer s3cret", `{"account":"DOR@ymail.com","ids":["INBOX:1","INBOX:2"]}`)
	var got mailReadResponse
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || !yahoo.read || !slices.Equal(yahoo.ids, []string{"INBOX:1", "INBOX:2"}) ||
		len(got.Results) != 2 || !got.Results[1].OK || got.Results[1].ID != "INBOX:2" {
		t.Errorf("yahoo: %d %s %+v", w.Code, w.Body, yahoo)
	}
	if post("Bearer s3cret", `{"account":"dor@ymail.com","ids":["INBOX:1"],"read":false}`); yahoo.read {
		t.Error("read:false marked read")
	}

	// Without modify access the account answers reconnect, per id, and Google is not called
	for _, account := range []string{"old@gmail.com", "nomail@x.org"} {
		w = post("Bearer s3cret", `{"account":"`+account+`","ids":["m1","m2"]}`)
		got = mailReadResponse{}
		json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusOK || len(got.Results) != 2 || got.Results[0].OK || !strings.Contains(got.Results[0].Error, "reconnect") {
			t.Errorf("%s: %d %s", account, w.Code, w.Body)
		}
	}
}

func TestGmailMarkRead(t *testing.T) {
	var bodies []map[string]any
	gmail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/messages/batchModify" || r.Header.Get("Authorization") != "Bearer access" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		if slices.Contains(body["ids"].([]any), any("scope")) {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":403,"message":"Insufficient Permission","errors":[{"reason":"insufficientPermissions"}]}}`))
			return
		}
		if slices.Contains(body["ids"].([]any), any("off")) {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":403,"message":"Gmail API has not been used","errors":[{"reason":"accessNotConfigured"}]}}`))
			return
		}
		if slices.Contains(body["ids"].([]any), any("bad")) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"code":400,"message":"Invalid id value","errors":[{"reason":"invalidArgument"}]}}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer gmail.Close()
	mailGmailAPI = gmail.URL
	defer func() { mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me" }()

	searcher := &gmailSearcher{account: "dor@gmail.com", modify: true, token: func(context.Context) (string, error) { return "access", nil }}
	mailGmailThreads.put("dor@gmail.com", "t1", gmailThread{unread: map[string]bool{"m1": true}}, mailGmailThreadTTL)
	mailGmailMessages.put("dor@gmail.com", "m1", mailMessage{ID: "m1", Subject: "hi", Unread: true}, mailGmailMessageTTL)
	results := searcher.markRead(t.Context(), []string{"m1", "m2"}, true)
	if len(results) != 2 || !results[0].OK || !results[1].OK {
		t.Fatalf("results %+v", results)
	}
	if _, cached := mailGmailThreads.get("dor@gmail.com", "t1"); cached {
		t.Error("thread cache kept the old unread state")
	}
	if cached, _ := mailGmailMessages.get("dor@gmail.com", "m1"); cached.Unread || cached.Subject != "hi" {
		t.Errorf("cached message after read: %+v", cached)
	}
	results = searcher.markRead(t.Context(), []string{"m1"}, false)
	if !results[0].OK {
		t.Fatalf("unread %+v", results)
	}
	if cached, _ := mailGmailMessages.get("dor@gmail.com", "m1"); !cached.Unread {
		t.Error("cached message still read after marking unread")
	}
	// A failed mark leaves the cache as it was
	searcher.markRead(t.Context(), []string{"m1", "bad"}, true)
	if cached, _ := mailGmailMessages.get("dor@gmail.com", "m1"); !cached.Unread {
		t.Error("failed mark changed the cached message")
	}
	results = searcher.markRead(t.Context(), []string{"m1", "bad"}, true)
	if results[0].OK || results[1].OK || !strings.Contains(results[1].Error, "Invalid id value") {
		t.Fatalf("bad id %+v", results)
	}
	if results = searcher.markRead(t.Context(), []string{"scope"}, true); !strings.Contains(results[0].Error, "reconnect") {
		t.Errorf("insufficient scope %+v", results)
	}
	if results = searcher.markRead(t.Context(), []string{"off"}, true); !strings.Contains(results[0].Error, "accessNotConfigured") {
		t.Errorf("other 403 %+v", results)
	}
	want := []string{`{"ids":["m1","m2"],"removeLabelIds":["UNREAD"]}`, `{"addLabelIds":["UNREAD"],"ids":["m1"]}`}
	for i, w := range want {
		if got, _ := json.Marshal(bodies[i]); string(got) != w {
			t.Errorf("body %d: %s, want %s", i, got, w)
		}
	}
}

func TestIMAPMarkRead(t *testing.T) {
	user := imapmemserver.NewUser("dor", "app-password")
	user.Create("INBOX", nil)
	for range 2 {
		if _, err := user.Append("INBOX", strings.NewReader("Subject: hi\r\n\r\nbody\r\n"), &imap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	mem := imapmemserver.New()
	mem.AddUser(user)
	tlsServer := httptest.NewUnstartedServer(nil)
	tlsServer.StartTLS()
	defer tlsServer.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: tlsServer.TLS.Certificates})
	if err != nil {
		t.Fatal(err)
	}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}},
		InsecureAuth: true,
	})
	go server.Serve(ln)
	defer server.Close()
	searcher := &imapMailSearcher{addr: ln.Addr().String(), user: "dor", password: "app-password",
		tlsConfig: tlsServer.Client().Transport.(*http.Transport).TLSClientConfig}
	unseen := func() uint32 {
		status, _ := user.Status("INBOX", &imap.StatusOptions{NumUnseen: true})
		return *status.NumUnseen
	}

	results := searcher.markRead(t.Context(), []string{"INBOX:1", "nope", "Gone:3", "INBOX:9"}, true)
	if !results[0].OK || results[1].OK || results[2].OK || results[2].ID != "Gone:3" || results[3].OK || results[3].Error != errMailNotFound.Error() {
		t.Fatalf("results %+v", results)
	}
	if n := unseen(); n != 1 {
		t.Fatalf("unseen after read: %d", n)
	}
	if results = searcher.markRead(t.Context(), []string{"INBOX:1", "INBOX:2"}, true); !results[1].OK || unseen() != 0 {
		t.Fatalf("both read: %+v unseen %d", results, unseen())
	}
	if results = searcher.markRead(t.Context(), []string{"INBOX:2"}, false); !results[0].OK || unseen() != 1 {
		t.Fatalf("unread: %+v unseen %d", results, unseen())
	}
}
