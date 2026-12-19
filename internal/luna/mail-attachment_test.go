package luna

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

const testPDF = "%PDF-1.4\n1 0 obj << >> endobj\ntrailer << >>\n%%EOF\n"

func TestMailAttachmentHandler(t *testing.T) {
	receipt := mailAttachment{ID: "2", Filename: "receipt (1).pdf", MimeType: "application/pdf", Size: int64(len(testPDF))}
	huge := mailAttachment{ID: "3", Filename: "big.zip", MimeType: "application/zip", Size: mailAttachmentCap + 1}
	odd := mailAttachment{ID: "4", Filename: "", MimeType: "not a type"}
	yahoo := &fakeMailSearcher{
		messages: []mailMessage{{ID: "INBOX:7", Subject: "Receipt", attachments: []mailAttachment{receipt, huge, odd}}, {ID: "INBOX:8"}},
		files:    map[string][]byte{"INBOX:7/2": []byte(testPDF), "INBOX:7/4": []byte("x")},
	}
	broken := &fakeMailSearcher{err: errors.New("imap down")}
	sources := []mailSource{{"dor@ymail.com", yahoo}, {"work@x.org", broken}}
	list := func() ([]mailSource, []string, error) { return sources, nil, nil }
	attachments := newMailAttachmentHandler("s3cret", list)
	messages := newMailMessageHandler("s3cret", list)
	get := func(handler http.Handler, url, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// The message lists its attachments, and a message without any lists none
	w := get(messages, "/api/mail/message?account=dor@ymail.com&id=INBOX:7", "Bearer s3cret")
	var got struct {
		Subject     string           `json:"subject"`
		Attachments []mailAttachment `json:"attachments"`
	}
	if json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || got.Subject != "Receipt" || len(got.Attachments) != 3 || got.Attachments[0] != receipt {
		t.Errorf("message: %d %s", w.Code, w.Body)
	}
	if w := get(messages, "/api/mail/message?account=dor@ymail.com&id=INBOX:8", "Bearer s3cret"); !strings.Contains(w.Body.String(), `"attachments":[]`) {
		t.Errorf("no attachments: %s", w.Body)
	}

	w = get(attachments, "/api/mail/attachment?account=DOR@ymail.com&id=INBOX:7&attachment=2", "Bearer s3cret")
	if w.Code != http.StatusOK || w.Body.String() != testPDF || w.Header().Get("Content-Type") != "application/pdf" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="receipt (1).pdf"` || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("download: %d %v %q", w.Code, w.Header(), w.Body)
	}
	if w := get(attachments, "/api/mail/attachment?account=dor@ymail.com&id=INBOX:7&attachment=4", "Bearer s3cret"); w.Code != http.StatusOK ||
		w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Content-Disposition") != "attachment" {
		t.Errorf("unnamed, bad type: %d %v", w.Code, w.Header())
	}
	for url, want := range map[string]int{
		"/api/mail/attachment?account=dor@ymail.com&id=INBOX:7":              http.StatusBadRequest,
		"/api/mail/attachment?account=dor@ymail.com&attachment=2":            http.StatusBadRequest,
		"/api/mail/attachment?account=nobody@x.org&id=INBOX:7&attachment=2":  http.StatusNotFound,
		"/api/mail/attachment?account=dor@ymail.com&id=INBOX:9&attachment=2": http.StatusNotFound,
		"/api/mail/attachment?account=dor@ymail.com&id=INBOX:7&attachment=9": http.StatusNotFound,
		"/api/mail/attachment?account=dor@ymail.com&id=INBOX:7&attachment=3": http.StatusRequestEntityTooLarge,
		"/api/mail/attachment?account=work@x.org&id=1&attachment=2":          http.StatusBadGateway,
	} {
		if w := get(attachments, url, "Bearer s3cret"); w.Code != want || strings.Contains(w.Body.String(), "imap down") {
			t.Errorf("%s: got %d %q, want %d", url, w.Code, w.Body, want)
		}
	}
	if w := get(attachments, "/api/mail/attachment?account=dor@ymail.com&id=INBOX:7&attachment=2", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", w.Code)
	}
}

func TestGmailAttachment(t *testing.T) {
	b64 := func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }
	reads := 0
	gmail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("%s %s: a download must only read", r.Method, r.URL.Path)
		}
		switch r.URL.Path {
		case "/messages/m1":
			reads++
			w.Write([]byte(`{"id":"m1","threadId":"t1","labelIds":["UNREAD"],"internalDate":"1765965600000","payload":{
				"partId":"","mimeType":"multipart/mixed","headers":[{"name":"Subject","value":"Receipt"}],"parts":[
				{"partId":"0","mimeType":"text/plain","filename":"","body":{"size":5,"data":"` + b64("Hello") + `"}},
				{"partId":"1","mimeType":"application/pdf","filename":"receipt.pdf","body":{"size":` + strconv.Itoa(len(testPDF)) + `,"attachmentId":"remote-` + strconv.Itoa(reads) + `"}},
				{"partId":"2","mimeType":"text/plain","filename":"note.txt","body":{"size":4,"data":"` + b64("note") + `"}},
				{"partId":"3","mimeType":"application/zip","filename":"big.zip","body":{"size":26214401,"attachmentId":"z"}}]}}`))
		case "/messages/m1/attachments/remote-1", "/messages/m1/attachments/remote-2", "/messages/m1/attachments/remote-3":
			w.Write([]byte(`{"size":` + strconv.Itoa(len(testPDF)) + `,"data":"` + b64(testPDF) + `"}`))
		case "/threads/t1":
			w.Write([]byte(`{"messages":[{"id":"m1","labelIds":["UNREAD"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gmail.Close()
	mailGmailAPI = gmail.URL
	defer func() { mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me" }()

	searcher := &gmailSearcher{account: "attach@x.org", token: func(ctx context.Context) (string, error) { return "access", nil }}
	message, err := searcher.message(t.Context(), "m1")
	if err != nil || len(message.attachments) != 3 || message.attachments[0] != (mailAttachment{ID: "1", Filename: "receipt.pdf", MimeType: "application/pdf", Size: int64(len(testPDF))}) {
		t.Fatalf("message %+v %v", message.attachments, err)
	}
	if attachment, data, err := searcher.attachment(t.Context(), "m1", "1"); err != nil || string(data) != testPDF || attachment.Filename != "receipt.pdf" {
		t.Errorf("remote: %+v %q %v", attachment, data, err)
	}
	if _, data, err := searcher.attachment(t.Context(), "m1", "2"); err != nil || string(data) != "note" {
		t.Errorf("inline: %q %v", data, err)
	}
	if _, _, err := searcher.attachment(t.Context(), "m1", "3"); !errors.Is(err, errMailAttachmentTooLarge) {
		t.Errorf("too large: %v", err)
	}
	// The body part has no filename, so it is not an attachment
	for _, part := range []string{"0", "9"} {
		if _, _, err := searcher.attachment(t.Context(), "m1", part); !errors.Is(err, errMailNotFound) {
			t.Errorf("part %s: %v", part, err)
		}
	}
	if _, _, err := searcher.attachment(t.Context(), "gone", "1"); !errors.Is(err, errMailNotFound) {
		t.Errorf("unknown message: %v", err)
	}
}

const testReceiptMail = "From: Shop <orders@shop.example>\r\n" +
	"To: dor@ymail.com\r\n" +
	"Subject: Your receipt\r\n" +
	"Date: Mon, 15 Dec 2025 10:00:00 +0000\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=b1\r\n" +
	"\r\n" +
	"--b1\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Thanks for your order\r\n" +
	"--b1\r\n" +
	"Content-Type: application/pdf; name=\"receipt.pdf\"\r\n" +
	"Content-Disposition: attachment; filename=\"receipt.pdf\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"JVBERi0xLjQKMSAwIG9iaiA8PCA+PiBlbmRvYmoKdHJhaWxlciA8PCA+PgolJUVPRgo=\r\n" +
	"--b1--\r\n"

func TestIMAPAttachment(t *testing.T) {
	user := imapmemserver.NewUser("dor", "app-password")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{testReceiptMail, testOtherMail} {
		if _, err := user.Append("INBOX", bytes.NewReader([]byte(raw)), &imap.AppendOptions{}); err != nil {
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
	searcher := &imapMailSearcher{
		addr: ln.Addr().String(), user: "dor", password: "app-password",
		tlsConfig: tlsServer.Client().Transport.(*http.Transport).TLSClientConfig,
	}

	message, err := searcher.message(t.Context(), "INBOX:1")
	if err != nil || message.BodyText != "Thanks for your order" || len(message.attachments) != 1 {
		t.Fatalf("message %+v %v", message, err)
	}
	if got := message.attachments[0]; got.ID != "2" || got.Filename != "receipt.pdf" || got.MimeType != "application/pdf" || got.Size < 40 || got.Size > 60 {
		t.Errorf("listed %+v", got)
	}
	if other, err := searcher.message(t.Context(), "INBOX:2"); err != nil || len(other.attachments) != 0 {
		t.Errorf("plain message %+v %v", other.attachments, err)
	}
	attachment, data, err := searcher.attachment(t.Context(), "INBOX:1", "2")
	if err != nil || string(data) != testPDF || attachment.Filename != "receipt.pdf" {
		t.Errorf("download %+v %q %v", attachment, data, err)
	}
	for _, c := range [][2]string{{"INBOX:1", "1"}, {"INBOX:1", "3"}, {"INBOX:1", "02"}, {"INBOX:1", "x"}, {"INBOX:9", "2"}, {"Missing:1", "2"}} {
		if _, _, err := searcher.attachment(t.Context(), c[0], c[1]); !errors.Is(err, errMailNotFound) {
			t.Errorf("%v: want not found, got %v", c, err)
		}
	}
	status, err := user.Status("INBOX", &imap.StatusOptions{NumUnseen: true})
	if err != nil || *status.NumUnseen != 2 {
		t.Errorf("a message was marked read (%v)", err)
	}
}

func TestDecodeMailPart(t *testing.T) {
	for _, c := range []struct{ raw, encoding, want string }{
		{"aGVs\r\nbG8=\r\n", "BASE64", "hello"},
		{"aGVsbG8", "base64", "hello"},
		{"caf=C3=A9=\r\n!", "quoted-printable", "café!"},
		{"plain", "7bit", "plain"},
	} {
		if got, err := decodeMailPart([]byte(c.raw), c.encoding); err != nil || string(got) != c.want {
			t.Errorf("%q %s: got %q %v", c.raw, c.encoding, got, err)
		}
	}
}
