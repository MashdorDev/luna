package luna

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
	query    *mailQuery
	block    bool
	files    map[string][]byte
}

func (f *fakeMailSearcher) search(ctx context.Context, query mailQuery) ([]mailMessage, error) {
	f.query = &query
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.messages, f.err
}

func (f *fakeMailSearcher) message(ctx context.Context, id string) (mailMessage, error) {
	if f.err != nil {
		return mailMessage{}, f.err
	}
	for _, message := range f.messages {
		if message.ID == id {
			return message, nil
		}
	}
	return mailMessage{}, errMailNotFound
}

// Serves the attachments listed on its messages, with bytes from files by "id/attachment"
func (f *fakeMailSearcher) attachment(ctx context.Context, id, attachmentID string) (mailAttachment, []byte, error) {
	message, err := f.message(ctx, id)
	if err != nil {
		return mailAttachment{}, nil, err
	}
	for _, attachment := range message.attachments {
		if attachment.ID == attachmentID {
			if attachment.Size > mailAttachmentCap {
				return mailAttachment{}, nil, errMailAttachmentTooLarge
			}
			return attachment, f.files[id+"/"+attachmentID], nil
		}
	}
	return mailAttachment{}, nil, errMailNotFound
}

func TestMailMessageHandler(t *testing.T) {
	yahoo := &fakeMailSearcher{messages: []mailMessage{{ID: "INBOX:7", Subject: "Booking", Unread: true}}}
	broken := &fakeMailSearcher{err: errors.New("imap down")}
	sources := []mailSource{{"dor@ymail.com", yahoo}, {"work@x.org", broken}}
	var listErr error
	handler := newMailMessageHandler("s3cret", func() ([]mailSource, []string, error) {
		return slices.Clone(sources), []string{"old@x.org"}, listErr
	})
	get := func(url, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	if w := get("/api/mail/message?account=dor@ymail.com&id=INBOX:7", "Bearer wrong"); w.Code != http.StatusUnauthorized {
		t.Errorf("bad token: %d", w.Code)
	}
	w := get("/api/mail/message?account=DOR@ymail.com&id=INBOX:7", "Bearer s3cret")
	var got map[string]any
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || got["account"] != "dor@ymail.com" || got["id"] != "INBOX:7" || got["subject"] != "Booking" || got["unread"] != true {
		t.Errorf("found: %d %s", w.Code, w.Body)
	}
	for url, want := range map[string]int{
		"/api/mail/message?id=INBOX:7":                       http.StatusBadRequest,
		"/api/mail/message?account=dor@ymail.com":            http.StatusBadRequest,
		"/api/mail/message?account=nobody@x.org&id=INBOX:7":  http.StatusNotFound,
		"/api/mail/message?account=old@x.org&id=INBOX:7":     http.StatusNotFound,
		"/api/mail/message?account=dor@ymail.com&id=INBOX:8": http.StatusNotFound,
		"/api/mail/message?account=work@x.org&id=1":          http.StatusBadGateway,
	} {
		if w := get(url, "Bearer s3cret"); w.Code != want || strings.Contains(w.Body.String(), "imap down") {
			t.Errorf("%s: got %d %q, want %d", url, w.Code, w.Body, want)
		}
	}
	// The account list failing is a provider failure unless the mailbox is still listed
	listErr = errors.New("store unreadable")
	if w := get("/api/mail/message?account=g@x.org&id=1", "Bearer s3cret"); w.Code != http.StatusBadGateway {
		t.Errorf("list failed: %d", w.Code)
	}
	if w := get("/api/mail/message?account=dor@ymail.com&id=INBOX:7", "Bearer s3cret"); w.Code != http.StatusOK {
		t.Errorf("list failed, static mailbox: %d", w.Code)
	}
}

func TestMailSearchHandler(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 9, 0, 0, 0, time.UTC) }
	yahoo := &fakeMailSearcher{messages: []mailMessage{{ID: "INBOX:7", Date: day(10), BodyText: "Confirmation 12345"}}}
	gmail := &fakeMailSearcher{messages: []mailMessage{{ID: "g2", Date: day(12)}, {ID: "g1", Date: day(5)}}}
	broken := &fakeMailSearcher{err: errors.New("token refused for secret-ish detail")}
	sources := []mailSource{{"dor@ymail.com", yahoo}, {"dor@gmail.com", gmail}, {"work@x.org", broken}}
	handler := newMailSearchHandler("s3cret", func() ([]mailSource, []string, error) {
		return slices.Clone(sources), []string{"old@x.org"}, nil
	})
	get := func(url, auth string) (*httptest.ResponseRecorder, mailSearchResponse) {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var body mailSearchResponse
		json.Unmarshal(w.Body.Bytes(), &body)
		return w, body
	}

	for _, auth := range []string{"", "Bearer wrong", "s3cret", "Bearer s3cret2"} {
		if w, _ := get("/api/mail/search?q=hotel", auth); w.Code != http.StatusUnauthorized || yahoo.query != nil {
			t.Errorf("auth %q: got %d", auth, w.Code)
		}
	}

	w, got := get("/api/mail/search?q=Monterrey+hotel&limit=300", "Bearer s3cret")
	ids := []string{}
	for _, m := range got.Results {
		ids = append(ids, m.Account+"/"+m.ID)
	}
	if w.Code != http.StatusOK || strings.Join(ids, ",") != "dor@gmail.com/g2,dor@ymail.com/INBOX:7,dor@gmail.com/g1" {
		t.Fatalf("got %d %v", w.Code, ids)
	}
	if len(got.Errors) != 1 || got.Errors[0] != (mailAccountError{"work@x.org", "search failed"}) || strings.Contains(w.Body.String(), "secret-ish") {
		t.Errorf("errors %+v", got.Errors)
	}
	if strings.Join(got.Skipped, ",") != "old@x.org" {
		t.Errorf("skipped %v", got.Skipped)
	}
	if q := gmail.query; q.raw != "Monterrey hotel" || q.limit != 51 || strings.Join(q.words, ",") != "Monterrey,hotel" {
		t.Errorf("searcher got %+v", q)
	}

	if _, got := get("/api/mail/search?q=x&limit=2", "Bearer s3cret"); len(got.Results) != 2 || got.Results[1].ID != "INBOX:7" || got.Next != 2 {
		t.Errorf("limit 2: %+v", got)
	}
	// The second page carries on from the first, with no next once it is the last
	if w, got := get("/api/mail/search?q=x&limit=2&offset=2", "Bearer s3cret"); w.Code != http.StatusOK || len(got.Results) != 1 || got.Results[0].ID != "g1" || got.Next != 0 || gmail.query.limit != 5 {
		t.Errorf("page 2: %d %+v", w.Code, got)
	}
	if w, got := get("/api/mail/search?q=x&offset=9", "Bearer s3cret"); w.Code != http.StatusOK || len(got.Results) != 0 || got.Next != 0 {
		t.Errorf("past the end: %d %+v", w.Code, got)
	}
	if w, _ := get("/api/mail/search?q=x", "Bearer s3cret"); strings.Contains(w.Body.String(), `"next"`) {
		t.Errorf("one page has a next: %s", w.Body)
	}
	for _, offset := range []string{"-1", "x", "151"} {
		if w, _ := get("/api/mail/search?q=x&limit=50&offset="+offset, "Bearer s3cret"); w.Code != http.StatusBadRequest {
			t.Errorf("offset %s: got %d", offset, w.Code)
		}
	}
	gmail.query = nil
	if w, got := get("/api/mail/search?q=x&account=DOR@ymail.com", "Bearer s3cret"); w.Code != http.StatusOK || len(got.Results) != 1 || gmail.query != nil || len(got.Errors) != 0 || len(got.Skipped) != 0 {
		t.Errorf("one account: %d %+v", w.Code, got)
	}
	if w, _ := get("/api/mail/search?q=x&account=nobody@x.org", "Bearer s3cret"); w.Code != http.StatusNotFound {
		t.Errorf("unknown account: %d", w.Code)
	}
	if w, _ := get("/api/mail/search", "Bearer s3cret"); w.Code != http.StatusBadRequest {
		t.Errorf("no query: got %d", w.Code)
	}

	// An unreadable account store is listed, and the mailboxes that answer still count
	unreadable := newMailSearchHandler("s3cret", func() ([]mailSource, []string, error) {
		return []mailSource{{"dor@ymail.com", yahoo}}, nil, errors.New("store")
	})
	r := httptest.NewRequest("GET", "/api/mail/search?q=a", nil)
	r.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	unreadable.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account":"google"`) || !strings.Contains(rec.Body.String(), "INBOX:7") {
		t.Errorf("unreadable store: %d %s", rec.Code, rec.Body)
	}

	// Every mailbox failing is a failed search
	yahoo.err, gmail.err = errors.New("imap down"), errors.New("gmail down")
	if w, _ := get("/api/mail/search?q=a", "Bearer s3cret"); w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "imap down") {
		t.Errorf("failure: got %d %q", w.Code, w.Body)
	}
}

func TestMailSearchSlowAccountTimesOut(t *testing.T) {
	sources := []mailSource{{"slow@x.org", &fakeMailSearcher{block: true}}, {"fast@x.org", &fakeMailSearcher{messages: []mailMessage{{ID: "1"}}}}}
	handler := newMailSearchHandler("t", func() ([]mailSource, []string, error) { return sources, nil, nil })
	r := httptest.NewRequest("GET", "/api/mail/search?q=a", nil)
	r.Header.Set("Authorization", "Bearer t")
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Millisecond)
	defer cancel()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r.WithContext(ctx))
	var got mailSearchResponse
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || len(got.Results) != 1 || len(got.Errors) != 1 || got.Errors[0] != (mailAccountError{"slow@x.org", "timed out"}) {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestParseMailQuery(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		q, words      string
		since, before time.Time
	}{
		{"Monterrey hotel", "Monterrey,hotel", now.Add(-mailSearchWindow), time.Time{}},
		{"from:sam@x.org newer_than:7d is:unread", "sam@x.org", now.AddDate(0, 0, -7), time.Time{}},
		{`subject:"flight change" -label:spam OR has:attachment after:2026/12/01`, "flight,change", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Time{}},
		{"newer_than:2m after:2026-12-10 10:30", "10:30", time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), time.Time{}},
		{"to:(ana) newer_than:1y newer_than:bad", "ana", now.AddDate(-1, 0, 0), time.Time{}},
		{"after:2026/06/01 before:2026/07/01 receipt", "receipt", time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)},
		{"receipt before:2026-07-01 older_than:1y before:bad older_than:3w", "receipt", now.AddDate(-1, 0, 0).Add(-mailSearchWindow), now.AddDate(-1, 0, 0)},
		{"invoice before:2027/01/01", "invoice", now.Add(-mailSearchWindow), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		got, ok := parseMailQuery(tc.q, now)
		if wantAny := strings.Contains(tc.q, " OR "); got.anyWord != wantAny || got.unread != strings.Contains(tc.q, "is:unread") {
			t.Errorf("%q: anyWord %v unread %v", tc.q, got.anyWord, got.unread)
		}
		if !ok || got.raw != tc.q || strings.Join(got.words, ",") != tc.words || !got.since.Equal(tc.since) || !got.before.Equal(tc.before) {
			t.Errorf("%q: got %v %+v", tc.q, ok, got)
		}
	}
	if _, ok := parseMailQuery("  ", now); ok {
		t.Error("blank query accepted")
	}
}

func TestMailSearchDisabledWithoutEnv(t *testing.T) {
	t.Setenv("LUNA_YMAIL_USER", "dor@example.com")
	t.Setenv("LUNA_YMAIL_APP_PASSWORD", "app-password")
	t.Setenv("LUNA_MAIL_API_TOKEN", "")
	if newMailSearchHandlerFromEnv(nil) != nil {
		t.Error("enabled without a token")
	}
	t.Setenv("LUNA_MAIL_API_TOKEN", "token")
	if newMailSearchHandlerFromEnv(nil) == nil {
		t.Error("disabled with everything set")
	}
	t.Setenv("LUNA_YMAIL_USER", "")
	if newMailSearchHandlerFromEnv(nil) != nil {
		t.Error("enabled with no mailbox")
	}
	if newMailSearchHandlerFromEnv(&calendarConnect{}) == nil {
		t.Error("disabled with Google accounts connected")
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
	appendAt := func(folder string, at time.Time, raw string) {
		if _, err := user.Append(folder, bytes.NewReader([]byte(raw)), &imap.AppendOptions{Time: at}); err != nil {
			t.Fatal(err)
		}
	}
	appendMail("INBOX", testOtherMail)
	appendMail("Archive", testHotelMail)
	mem := imapmemserver.New()
	var brokenFolders atomic.Pointer[[]string]
	var sessions sessionCount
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
			sessions.open()
			return &flakySession{Session: mem.NewSession(), broken: &brokenFolders, sessions: &sessions}, nil, nil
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
	got, err := searcher.search(context.Background(), mailQuery{words: []string{"monterrey"}, since: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), limit: 10})
	if err != nil || len(got) != 1 || got[0].ID != "Archive:1" || got[0].Subject != "Booking confirmed" ||
		got[0].From != `"Hotel Monterrey" <stay@hotel.example>` || got[0].BodyText != "Monterrey hotel Confirmation MTY-778" || !got[0].Unread {
		t.Fatalf("got %+v", got)
	}

	if got, err := searcher.search(context.Background(), mailQuery{words: []string{"cruise"}, since: since, limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("no hits: got %+v, %v", got, err)
	}
	// The test mail arrived today, so it is before tomorrow and not before yesterday
	if got, err := searcher.search(context.Background(), mailQuery{words: []string{"monterrey"}, since: since, before: time.Now().AddDate(0, 0, 2), limit: 10}); err != nil || len(got) != 1 {
		t.Fatalf("before tomorrow: got %+v, %v", got, err)
	}
	if got, err := searcher.search(context.Background(), mailQuery{words: []string{"monterrey"}, since: since, before: time.Now().AddDate(0, 0, -1), limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("before yesterday: got %+v, %v", got, err)
	}
	if got, err := searcher.search(context.Background(), mailQuery{words: []string{"cruise", "monterrey", "deals"}, anyWord: true, unread: true, since: since, limit: 10}); err != nil || len(got) != 2 {
		t.Fatalf("any word: got %+v, %v", got, err)
	}

	// A folder that cannot be opened is skipped, the others still answer
	brokenFolders.Store(&[]string{"INBOX"})
	if got, err := searcher.search(context.Background(), mailQuery{words: []string{"monterrey"}, since: since, limit: 10}); err != nil || len(got) != 1 || got[0].ID != "Archive:1" {
		t.Fatalf("one folder broken: got %+v, %v", got, err)
	}
	brokenFolders.Store(&[]string{"INBOX", "Archive"})
	if _, err := searcher.search(context.Background(), mailQuery{words: []string{"monterrey"}, since: since, limit: 10}); err == nil {
		t.Fatal("all folders broken: want an error")
	}
	brokenFolders.Store(nil)

	one, err := searcher.message(context.Background(), "Archive:1")
	if err != nil || one.ID != "Archive:1" || one.Subject != "Booking confirmed" || one.BodyText != "Monterrey hotel Confirmation MTY-778" || !one.Unread {
		t.Fatalf("by id: got %+v, %v", one, err)
	}
	for _, id := range []string{"Archive:2", "Missing:1", "Archive", "Archive:x", ":1"} {
		if _, err := searcher.message(context.Background(), id); !errors.Is(err, errMailNotFound) {
			t.Errorf("%s: want not found, got %v", id, err)
		}
	}

	// A refusal with a code other than NONEXISTENT is a provider failure, not a missing message
	brokenFolders.Store(&[]string{"Archive"})
	if _, err := searcher.message(context.Background(), "Archive:1"); err == nil || errors.Is(err, errMailNotFound) {
		t.Errorf("unavailable folder: want a failure, got %v", err)
	}
	brokenFolders.Store(nil)

	for _, folder := range []string{"INBOX", "Archive"} {
		status, err := user.Status(folder, &imap.StatusOptions{NumUnseen: true})
		if err != nil || *status.NumUnseen != 1 {
			t.Errorf("%s: a message was marked read (%v)", folder, err)
		}
	}

	// More hits than one batch: bodies come over several sessions, only for the hits kept
	// after the merge, each on its own message, newest first across both folders
	base := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	for i := range 20 {
		folder := "INBOX"
		if i%3 == 0 {
			folder = "Archive"
		}
		appendAt(folder, base.Add(time.Duration(i)*time.Hour), fmt.Sprintf("From: billing@shop.example\r\nSubject: Invoice %d\r\nDate: %s\r\n\r\nInvoice number %d is paid.\r\n",
			i, base.Add(time.Duration(i)*time.Hour).Format(time.RFC1123Z), i))
	}
	checkInvoices := func(name string) {
		t.Helper()
		got, err := searcher.search(context.Background(), mailQuery{words: []string{"invoice"}, since: since, limit: 15})
		if err != nil || len(got) != 15 {
			t.Fatalf("%s: got %d hits, %v", name, len(got), err)
		}
		for i, msg := range got {
			n := 19 - i
			if msg.Subject != fmt.Sprintf("Invoice %d", n) || msg.BodyText != fmt.Sprintf("Invoice number %d is paid.", n) || msg.Snippet != msg.BodyText {
				t.Fatalf("%s: hit %d is %+v", name, i, msg)
			}
		}
	}
	sessions.peak.Store(0)
	checkInvoices("many hits")
	// Sessions of the last search may still be closing, so only the floor is exact
	if peak := sessions.peak.Load(); peak < 2 {
		t.Errorf("bodies read over %d sessions, want several", peak)
	}
	// Extra sessions that cannot log in leave the whole read to the first
	sessions.logins.Store(1)
	sessions.limited.Store(true)
	checkInvoices("no extra sessions")
	sessions.limited.Store(false)

	// A failed body fetch leaves that batch without bodies and keeps the hits; with every
	// fetch failing the search fails
	sessions.failBodies.Store(1)
	got, err = searcher.search(context.Background(), mailQuery{words: []string{"invoice"}, since: since, limit: 15})
	empty := 0
	for _, msg := range got {
		if msg.BodyText == "" {
			empty++
		}
	}
	if err != nil || len(got) != 15 || empty == 0 || empty > mailFetchBatch {
		t.Fatalf("one fetch failed: %d hits, %d without body, %v", len(got), empty, err)
	}
	sessions.failBodies.Store(1000)
	if _, err := searcher.search(context.Background(), mailQuery{words: []string{"invoice"}, since: since, limit: 15}); err == nil {
		t.Fatal("every fetch failed: want an error")
	}
	sessions.failBodies.Store(0)
}

// Counts the test server's open sessions; when limited, logins is how many more
// logins it accepts
type sessionCount struct {
	active, peak, logins atomic.Int32
	limited              atomic.Bool
	// How many more body fetches fail
	failBodies atomic.Int32
}

func (c *sessionCount) open() {
	n := c.active.Add(1)
	for peak := c.peak.Load(); n > peak && !c.peak.CompareAndSwap(peak, n); peak = c.peak.Load() {
	}
}

// Fails EXAMINE on the folders listed in broken, to test a folder that cannot be opened
type flakySession struct {
	imapserver.Session
	broken   *atomic.Pointer[[]string]
	sessions *sessionCount
}

func (s *flakySession) Login(username, password string) error {
	if s.sessions.limited.Load() && s.sessions.logins.Add(-1) < 0 {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeLimit, Text: "too many sessions"}
	}
	return s.Session.Login(username, password)
}

func (s *flakySession) Fetch(w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	if len(options.BodySection) > 0 && s.sessions.failBodies.Add(-1) >= 0 {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "fetch failed"}
	}
	return s.Session.Fetch(w, numSet, options)
}

func (s *flakySession) Close() error {
	s.sessions.active.Add(-1)
	return s.Session.Close()
}

func (s *flakySession) Select(name string, options *imap.SelectOptions) (*imap.SelectData, error) {
	if b := s.broken.Load(); b != nil && slices.Contains(*b, name) {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeUnavailable, Text: "folder unavailable"}
	}
	return s.Session.Select(name, options)
}

// Search, read and send each build a searcher; they must still share one session
func TestIMAPLockPerAccount(t *testing.T) {
	search := &imapMailSearcher{user: "Dor@ymail.com"}
	send := &imapMailSearcher{user: "dor@ymail.com"}
	other := &imapMailSearcher{user: "someone@ymail.com"}
	unlock := search.lock()
	held, _ := mailIMAPLocks.Load("dor@ymail.com")
	if held.(*sync.Mutex).TryLock() {
		t.Fatal("a second searcher on the same account could log in alongside the first")
	}
	other.lock()()
	unlock()
	send.lock()()
}
