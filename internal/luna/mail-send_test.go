package luna

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type fakeMailTokens struct{ accounts map[string]bool }

func (f fakeMailTokens) mailAccount(email string) (bool, error) { return f.accounts[email], nil }
func (f fakeMailTokens) accessToken(context.Context, string) (string, bool, error) {
	return "access-1", true, nil
}

type fakeSMTP struct {
	from       string
	recipients []string
	message    []byte
}

func (f *fakeSMTP) sendMail(_ context.Context, from string, recipients []string, message []byte) error {
	f.from, f.recipients, f.message = from, recipients, message
	return nil
}

type fakeReplyLookup struct{}

func (fakeReplyLookup) replyHeaders(context.Context, string) (mailReplyHeaders, error) {
	return mailReplyHeaders{messageID: "<orig@yahoo.com>", references: "<root@x.com>", subject: "Dinner"}, nil
}

func mailTokenHash(token string) [32]byte { return sha256.Sum256([]byte("Bearer " + token)) }

func postMailSend(t *testing.T, handler http.Handler, auth string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", "/api/mail/send", bytes.NewReader(data))
	r.Header.Set("Authorization", auth)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func parseSent(t *testing.T, raw []byte) *mail.Message {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestMailSendGmailReply(t *testing.T) {
	var sentRaw []byte
	var sentThread string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-1" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/messages/m1":
			io.WriteString(w, `{"id":"m1","threadId":"t1","payload":{"headers":[
				{"name":"Message-Id","value":"<abc@mail.gmail.com>"},
				{"name":"References","value":"<root@mail.gmail.com>"},
				{"name":"Subject","value":"ארוחת ערב"}]}}`)
		case r.Method == "POST" && r.URL.Path == "/messages/send":
			var body struct{ Raw, ThreadID string }
			json.NewDecoder(r.Body).Decode(&body)
			sentRaw, _ = base64.URLEncoding.DecodeString(body.Raw)
			sentThread = body.ThreadID
			io.WriteString(w, `{"id":"m2","threadId":"t1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer func(old string) { gmailAPIBase = old }(gmailAPIBase)
	gmailAPIBase = server.URL

	handler := &mailSendHandler{token: mailTokenHash("secret"), google: fakeMailTokens{map[string]bool{"dor@gmail.com": true}}}
	w := postMailSend(t, handler, "Bearer secret", mailSendRequest{
		Account: "dor@gmail.com", To: []string{"Avi <avi@example.com>"}, Body: "שלום\nלהתראות", ReplyToID: "m1",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var got mailSent
	json.NewDecoder(w.Body).Decode(&got)
	if got != (mailSent{ID: "m2", ThreadID: "t1", Account: "dor@gmail.com"}) || sentThread != "t1" {
		t.Fatalf("got %+v, thread %q", got, sentThread)
	}
	msg := parseSent(t, sentRaw)
	decoded, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || decoded != "Re: ארוחת ערב" || strings.ContainsAny(msg.Header.Get("Subject"), "אר") {
		t.Errorf("subject %q decoded %q", msg.Header.Get("Subject"), decoded)
	}
	if msg.Header.Get("In-Reply-To") != "<abc@mail.gmail.com>" ||
		msg.Header.Get("References") != "<root@mail.gmail.com> <abc@mail.gmail.com>" ||
		msg.Header.Get("From") != `"Dor Zairi" <dor@gmail.com>` || msg.Header.Get("To") != `"Avi" <avi@example.com>` {
		t.Errorf("headers %v", msg.Header)
	}
	body, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, msg.Body))
	if string(body) != "שלום\r\nלהתראות" {
		t.Errorf("body %q", body)
	}
}

func TestMailSendRejects(t *testing.T) {
	smtp := &fakeSMTP{}
	handler := &mailSendHandler{token: mailTokenHash("secret"), google: fakeMailTokens{map[string]bool{}},
		ymail: "dorzairi@ymail.com", smtp: smtp, imap: fakeReplyLookup{}}
	ok := mailSendRequest{Account: "dorzairi@ymail.com", To: []string{"a@example.com"}, Body: "hi"}
	cases := []struct {
		name, auth string
		req        mailSendRequest
		want       int
	}{
		{"no token", "Bearer wrong", ok, http.StatusUnauthorized},
		{"no recipients", "Bearer secret", mailSendRequest{Account: ok.Account, Body: "hi"}, http.StatusBadRequest},
		{"empty body", "Bearer secret", mailSendRequest{Account: ok.Account, To: ok.To, Body: "  "}, http.StatusBadRequest},
		{"bad address", "Bearer secret", mailSendRequest{Account: ok.Account, To: []string{"a@x.com\r\nBcc: b@y.com"}, Body: "hi"}, http.StatusBadRequest},
		{"unknown account", "Bearer secret", mailSendRequest{Account: "other@gmail.com", To: ok.To, Body: "hi"}, http.StatusBadRequest},
	}
	for _, c := range cases {
		if w := postMailSend(t, handler, c.auth, c.req); w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.want)
		}
	}
	if smtp.message != nil {
		t.Fatal("a rejected request was sent")
	}
}

func TestMailSendYmailReply(t *testing.T) {
	smtp := &fakeSMTP{}
	handler := &mailSendHandler{token: mailTokenHash("secret"), ymail: "dorzairi@ymail.com", smtp: smtp, imap: fakeReplyLookup{}}
	w := postMailSend(t, handler, "Bearer secret", mailSendRequest{
		Account: "DorZairi@ymail.com", To: []string{"a@example.com"}, Cc: []string{"b@example.com"}, Body: "yes", ReplyToID: "INBOX:7",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var got mailSent
	json.NewDecoder(w.Body).Decode(&got)
	msg := parseSent(t, smtp.message)
	if smtp.from != "dorzairi@ymail.com" || strings.Join(smtp.recipients, ",") != "a@example.com,b@example.com" {
		t.Errorf("envelope %q %v", smtp.from, smtp.recipients)
	}
	if got.ID != msg.Header.Get("Message-ID") || !strings.HasSuffix(got.ID, "@ymail.com>") ||
		got.ThreadID != "<root@x.com>" || got.Account != "dorzairi@ymail.com" {
		t.Errorf("got %+v", got)
	}
	if msg.Header.Get("Subject") != "Re: Dinner" || msg.Header.Get("In-Reply-To") != "<orig@yahoo.com>" ||
		msg.Header.Get("References") != "<root@x.com> <orig@yahoo.com>" {
		t.Errorf("headers %v", msg.Header)
	}
}

func TestIMAPReplyHeaders(t *testing.T) {
	user := imapmemserver.NewUser("dor", "app-password")
	user.Create("INBOX", nil)
	raw := "Message-ID: <orig@yahoo.com>\r\nReferences: <root@x.com>\r\nSubject: =?utf-8?q?=D7=A9=D7=9C=D7=95=D7=9D?=\r\nFrom: a@example.com\r\n\r\nbody\r\n"
	if _, err := user.Append("INBOX", strings.NewReader(raw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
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
	got, err := searcher.replyHeaders(context.Background(), "INBOX:1")
	if err != nil || got != (mailReplyHeaders{messageID: "<orig@yahoo.com>", references: "<root@x.com>", subject: "שלום"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := searcher.replyHeaders(context.Background(), "INBOX:9"); !errors.Is(err, errMailNoOriginal) {
		t.Fatal("missing message: want an error")
	}
	status, _ := user.Status("INBOX", &imap.StatusOptions{NumUnseen: true})
	if *status.NumUnseen != 1 {
		t.Error("the original was marked read")
	}
}

func TestBuildMailMessageFoldsLongSubject(t *testing.T) {
	subject := strings.Repeat("ארוחת ערב עם המשפחה ביום שישי, ", 12) + "done"
	to := make([]string, 8)
	for i := range to {
		to[i] = "someone.with.a.long.name" + strings.Repeat("x", i) + "@example.com"
	}
	raw := buildMailMessage(mailSendRequest{Account: "dorzairi@ymail.com", To: to, Subject: subject, Body: "hi"}, mailReplyHeaders{}, "<id@ymail.com>")
	head, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	folds := 0
	for _, line := range strings.Split(head, "\r\n") {
		if len(line) > mailHeaderLine {
			t.Errorf("line of %d: %q", len(line), line)
		}
		if strings.HasPrefix(line, " ") {
			folds++
		}
	}
	if folds < 2 {
		t.Errorf("only %d folded lines in\n%s", folds, head)
	}
	msg := parseSent(t, raw)
	decoded, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || decoded != subject {
		t.Errorf("subject decoded %q, %v", decoded, err)
	}
	if list, err := msg.Header.AddressList("To"); err != nil || len(list) != len(to) {
		t.Errorf("to %v, %v", list, err)
	}
	if got := mailEncodeSubject("Re: Dinner"); got != "Re: Dinner" {
		t.Errorf("ascii subject %q", got)
	}
}
