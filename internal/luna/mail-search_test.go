package luna

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type fakeMailSearcher struct {
	messages []mailMessage
	err      error
	words    []string
	limit    int
}

func (f *fakeMailSearcher) search(_ context.Context, words []string, _ time.Time, limit int) ([]mailMessage, error) {
	f.words, f.limit = words, limit
	return f.messages, f.err
}

func TestMailSearchHandler(t *testing.T) {
	fake := &fakeMailSearcher{messages: []mailMessage{{ID: "INBOX:7", BodyText: "Confirmation 12345"}}}
	handler := newMailSearchHandler(fake, "s3cret")
	get := func(url, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	for _, auth := range []string{"", "Bearer wrong", "s3cret", "Bearer s3cret2"} {
		if w := get("/api/mail/search?q=hotel", auth); w.Code != http.StatusUnauthorized || fake.words != nil {
			t.Errorf("auth %q: got %d, searched %v", auth, w.Code, fake.words)
		}
	}

	w := get("/api/mail/search?q=Monterrey+hotel&limit=300", "Bearer s3cret")
	var got []mailMessage
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil || len(got) != 1 || got[0].BodyText != "Confirmation 12345" {
		t.Fatalf("got %d %q", w.Code, w.Body)
	}
	if strings.Join(fake.words, ",") != "Monterrey,hotel" || fake.limit != 50 {
		t.Errorf("searcher got %v, limit %d", fake.words, fake.limit)
	}

	fake.messages = nil
	if w := get("/api/mail/search?q=nothing", "Bearer s3cret"); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" || fake.limit != 10 {
		t.Errorf("empty result: got %d %q", w.Code, w.Body)
	}
	if w := get("/api/mail/search", "Bearer s3cret"); w.Code != http.StatusBadRequest {
		t.Errorf("no query: got %d", w.Code)
	}
	fake.err = errors.New("imap down")
	if w := get("/api/mail/search?q=a", "Bearer s3cret"); w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "imap down") {
		t.Errorf("failure: got %d %q", w.Code, w.Body)
	}
}

func TestMailSearchDisabledWithoutEnv(t *testing.T) {
	t.Setenv("LUNA_YMAIL_USER", "dor@example.com")
	t.Setenv("LUNA_YMAIL_APP_PASSWORD", "app-password")
	t.Setenv("LUNA_MAIL_API_TOKEN", "")
	if newMailSearchHandlerFromEnv() != nil {
		t.Error("enabled without a token")
	}
	t.Setenv("LUNA_MAIL_API_TOKEN", "token")
	if newMailSearchHandlerFromEnv() == nil {
		t.Error("disabled with everything set")
	}
}

const testHotelMail = "From: Hotel Monterrey <stay@hotel.example>\r\n" +
	"Subject: Booking confirmed\r\n" +
	"Content-Type: text/html; charset=utf-8\r\n\r\n" +
	"<html><head><style>p{}</style></head><body><p>Monterrey hotel</p><script>alert(1)</script><p>Confirmation <b>MTY-778</b></p></body></html>\r\n"

const testOtherMail = "From: news@shop.example\r\n" +
	"Subject: Weekly deals\r\n" +
	"\r\n" +
	"Nothing about travel.\r\n"

// Runs the IMAP code against an in-memory server over a loopback TLS listener
func TestIMAPMailSearcher(t *testing.T) {
	user := imapmemserver.NewUser("dor", "app-password")
	for _, name := range []string{"INBOX", "Archive"} {
		if err := user.Create(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	appendMail := func(folder, raw string) {
		if _, err := user.Append(folder, bytes.NewReader([]byte(raw)), &imap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	appendMail("INBOX", testOtherMail)
	appendMail("Archive", testHotelMail)
	mem := imapmemserver.New()
	var brokenFolders atomic.Pointer[[]string]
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
			return &flakySession{Session: mem.NewSession(), broken: &brokenFolders}, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}},
		InsecureAuth: true,
	})
	go server.Serve(ln)
	defer server.Close()

	searcher := &imapMailSearcher{
		addr: ln.Addr().String(), user: "dor", password: "app-password",
		tlsConfig: tlsServer.Client().Transport.(*http.Transport).TLSClientConfig,
	}
	since := time.Now().Add(-mailSearchWindow)
	got, err := searcher.search(context.Background(), []string{"monterrey"}, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), 10)
	if err != nil || len(got) != 1 || got[0].ID != "Archive:1" || got[0].Subject != "Booking confirmed" ||
		got[0].From != `"Hotel Monterrey" <stay@hotel.example>` || got[0].BodyText != "Monterrey hotel Confirmation MTY-778" {
		t.Fatalf("got %+v", got)
	}

	if got, err := searcher.search(context.Background(), []string{"cruise"}, since, 10); err != nil || len(got) != 0 {
		t.Fatalf("no hits: got %+v, %v", got, err)
	}

	// A folder that cannot be opened is skipped, the others still answer
	brokenFolders.Store(&[]string{"INBOX"})
	if got, err := searcher.search(context.Background(), []string{"monterrey"}, since, 10); err != nil || len(got) != 1 || got[0].ID != "Archive:1" {
		t.Fatalf("one folder broken: got %+v, %v", got, err)
	}
	brokenFolders.Store(&[]string{"INBOX", "Archive"})
	if _, err := searcher.search(context.Background(), []string{"monterrey"}, since, 10); err == nil {
		t.Fatal("all folders broken: want an error")
	}
	brokenFolders.Store(nil)

	for _, folder := range []string{"INBOX", "Archive"} {
		status, err := user.Status(folder, &imap.StatusOptions{NumUnseen: true})
		if err != nil || *status.NumUnseen != 1 {
			t.Errorf("%s: a message was marked read (%v)", folder, err)
		}
	}
}

// Fails EXAMINE on the folders listed in broken, to test a folder that cannot be opened
type flakySession struct {
	imapserver.Session
	broken *atomic.Pointer[[]string]
}

func (s *flakySession) Select(name string, options *imap.SelectOptions) (*imap.SelectData, error) {
	if b := s.broken.Load(); b != nil && slices.Contains(*b, name) {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "folder unavailable"}
	}
	return s.Session.Select(name, options)
}
