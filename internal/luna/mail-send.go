package luna

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Sends one message from a connected account when n8n asks. Luna never decides to
// send: the confirmation code check lives in n8n, before this endpoint is called.

const (
	mailDefaultSMTPAddr = "smtp.mail.yahoo.com:465"
	mailSendTimeout     = 30 * time.Second
)

// The reply_to_id does not name a message the account has
var errMailNoOriginal = errors.New("reply_to_id not found")

var gmailAPIBase = "https://gmail.googleapis.com/gmail/v1/users/me"

type mailSendRequest struct {
	Account   string   `json:"account"`
	To        []string `json:"to"`
	Cc        []string `json:"cc"`
	Subject   string   `json:"subject"`
	Body      string   `json:"body"`
	ReplyToID string   `json:"reply_to_id"`
}

type mailSent struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
	Account  string `json:"account"`
}

// What a reply copies from the message it answers
type mailReplyHeaders struct {
	messageID, references, subject, threadID string
}

type mailTokenSource interface {
	mailAccount(email string) (bool, error)
	accessToken(ctx context.Context, email string) (string, bool, error)
}

type mailSMTPSender interface {
	sendMail(ctx context.Context, from string, recipients []string, message []byte) error
}

type mailReplyLookup interface {
	replyHeaders(ctx context.Context, id string) (mailReplyHeaders, error)
}

type mailSendHandler struct {
	token  [32]byte
	google mailTokenSource // nil without connected Google accounts
	ymail  string          // the SMTP account, empty when not configured
	smtp   mailSMTPSender
	imap   mailReplyLookup
}

// Returns nil, and the route stays unmounted, without the API token or any account to send from
// The display name on every From header Luna sends
const mailFromName = "Dor Zairi"

func newMailSendHandlerFromEnv(connect *calendarConnect) http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	user, password := os.Getenv("LUNA_YMAIL_USER"), os.Getenv("LUNA_YMAIL_APP_PASSWORD")
	handler := &mailSendHandler{token: sha256.Sum256([]byte("Bearer " + token))}
	if connect != nil {
		handler.google = connect
	}
	if user != "" && password != "" {
		handler.ymail = user
		handler.smtp = &smtpMailSender{addr: cmp.Or(os.Getenv("LUNA_YMAIL_SMTP_ADDR"), mailDefaultSMTPAddr), user: user, password: password}
		handler.imap = &imapMailSearcher{addr: cmp.Or(os.Getenv("LUNA_YMAIL_IMAP_ADDR"), mailDefaultIMAPAddr), user: user, password: password}
	}
	if token == "" || (handler.google == nil && handler.ymail == "") {
		return nil
	}
	slog.Info("Mail send enabled", "google", handler.google != nil, "ymail", handler.ymail != "")
	return handler
}

func (h *mailSendHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(got[:], h.token[:]) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req mailSendRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "body must be JSON", http.StatusBadRequest)
		return
	}
	if len(req.To) == 0 || strings.TrimSpace(req.Body) == "" {
		http.Error(w, "to and body are required", http.StatusBadRequest)
		return
	}
	if strings.ContainsAny(req.Subject, "\r\n") {
		http.Error(w, "subject must be one line", http.StatusBadRequest)
		return
	}
	var recipients []string
	for _, list := range [][]string{req.To, req.Cc} {
		for _, raw := range list {
			addr, err := mail.ParseAddress(raw)
			if err != nil {
				http.Error(w, fmt.Sprintf("bad address %q", raw), http.StatusBadRequest)
				return
			}
			recipients = append(recipients, addr.Address)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), mailSendTimeout)
	defer cancel()
	var sent mailSent
	var err error
	switch {
	case h.ymail != "" && strings.EqualFold(req.Account, h.ymail):
		req.Account = h.ymail
		sent, err = h.sendSMTP(ctx, req, recipients)
	case h.google != nil:
		var known bool
		if known, err = h.google.mailAccount(req.Account); err == nil && !known {
			http.Error(w, fmt.Sprintf("account %q is not connected with mail access", req.Account), http.StatusBadRequest)
			return
		}
		var token string
		if err == nil {
			token, _, err = h.google.accessToken(ctx, req.Account)
		}
		if err == nil {
			sent, err = sendGmail(ctx, token, req)
		}
	default:
		http.Error(w, fmt.Sprintf("account %q is not connected with mail access", req.Account), http.StatusBadRequest)
		return
	}
	if errors.Is(err, errMailNoOriginal) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		slog.Error("Mail send failed", "account", req.Account, "to", recipients, "subject", req.Subject, "error", err)
		http.Error(w, "mail send failed", http.StatusBadGateway)
		return
	}
	sent.Account = req.Account
	slog.Info("Mail sent", "account", req.Account, "to", recipients, "subject", req.Subject, "id", sent.ID, "thread", sent.ThreadID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(sent)
}

func (h *mailSendHandler) sendSMTP(ctx context.Context, req mailSendRequest, recipients []string) (mailSent, error) {
	var reply mailReplyHeaders
	if req.ReplyToID != "" {
		var err error
		if reply, err = h.imap.replyHeaders(ctx, req.ReplyToID); err != nil {
			return mailSent{}, fmt.Errorf("reading the original: %w", err)
		}
	}
	domain := req.Account[strings.LastIndex(req.Account, "@")+1:]
	id := "<" + randomHex() + "@" + domain + ">"
	message := buildMailMessage(req, reply, id)
	if err := h.smtp.sendMail(ctx, req.Account, recipients, message); err != nil {
		return mailSent{}, err
	}
	// A Yahoo thread is named by its first message
	thread := cmp.Or(strings.Fields(reply.references + " " + reply.messageID)...)
	return mailSent{ID: id, ThreadID: cmp.Or(thread, id)}, nil
}

func sendGmail(ctx context.Context, token string, req mailSendRequest) (mailSent, error) {
	var reply mailReplyHeaders
	if req.ReplyToID != "" {
		target := gmailAPIBase + "/messages/" + url.PathEscape(req.ReplyToID) +
			"?format=metadata&metadataHeaders=Message-ID&metadataHeaders=References&metadataHeaders=Subject"
		request, err := http.NewRequestWithContext(ctx, "GET", target, nil)
		if err != nil {
			return mailSent{}, err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		original, err := cockpitFetch(request)
		if err != nil && strings.HasSuffix(err.Error(), "HTTP 404") {
			return mailSent{}, errMailNoOriginal
		}
		if err != nil {
			return mailSent{}, fmt.Errorf("reading the original: %w", err)
		}
		reply.threadID = original.Get("threadId").String()
		for _, header := range original.Get("payload.headers").Array() {
			value := header.Get("value").String()
			switch strings.ToLower(header.Get("name").String()) {
			case "message-id":
				reply.messageID = value
			case "references":
				reply.references = value
			case "subject":
				reply.subject, _ = new(mime.WordDecoder).DecodeHeader(value)
			}
		}
	}
	raw := buildMailMessage(req, reply, "")
	payload, _ := json.Marshal(struct {
		Raw      string `json:"raw"`
		ThreadID string `json:"threadId,omitempty"`
	}{base64.URLEncoding.EncodeToString(raw), reply.threadID})
	request, err := http.NewRequestWithContext(ctx, "POST", gmailAPIBase+"/messages/send", bytes.NewReader(payload))
	if err != nil {
		return mailSent{}, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	data, err := cockpitFetch(request)
	if err != nil {
		return mailSent{}, err
	}
	return mailSent{ID: data.Get("id").String(), ThreadID: data.Get("threadId").String()}, nil
}

// buildMailMessage writes an RFC 5322 message with a plain text UTF-8 body.
// Gmail fills in Message-ID itself, so messageID is empty there.
func buildMailMessage(req mailSendRequest, reply mailReplyHeaders, messageID string) []byte {
	var b strings.Builder
	// Folds at spaces so each line stays within mailHeaderLine where the words allow
	header := func(name, value string) {
		words := strings.Fields(value)
		if len(words) == 0 {
			return
		}
		line := name + ": " + words[0]
		for _, word := range words[1:] {
			if len(line)+1+len(word) > mailHeaderLine {
				b.WriteString(line + "\r\n")
				line = ""
			}
			line += " " + word
		}
		b.WriteString(line + "\r\n")
	}
	addresses := func(list []string) string {
		var out []string
		for _, raw := range list {
			if addr, err := mail.ParseAddress(raw); err == nil {
				out = append(out, addr.String())
			}
		}
		return strings.Join(out, ", ")
	}
	subject := req.Subject
	if reply.messageID != "" {
		subject = cmp.Or(subject, reply.subject)
		if !strings.HasPrefix(strings.ToLower(subject), "re:") {
			subject = "Re: " + subject
		}
	}
	header("From", (&mail.Address{Name: mailFromName, Address: req.Account}).String())
	header("To", addresses(req.To))
	header("Cc", addresses(req.Cc))
	header("Subject", mailEncodeSubject(subject))
	header("Date", time.Now().Format(time.RFC1123Z))
	header("Message-ID", messageID)
	header("In-Reply-To", reply.messageID)
	header("References", strings.TrimSpace(reply.references+" "+reply.messageID))
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=utf-8")
	header("Content-Transfer-Encoding", "base64")
	b.WriteString("\r\n")
	body := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(strings.ReplaceAll(req.Body, "\r\n", "\n"), "\n", "\r\n")))
	for len(body) > 76 {
		b.WriteString(body[:76] + "\r\n")
		body = body[76:]
	}
	b.WriteString(body + "\r\n")
	return []byte(b.String())
}

// The longest header line written, as RFC 2047 asks of lines holding encoded words
const mailHeaderLine = 76

// Bytes of UTF-8 per encoded word: 39 encode to 52 base64 characters, so a word is 64
// long and fits after "Subject: " and on a folded line
const mailSubjectChunk = 39

// mailEncodeSubject leaves a plain ASCII subject alone and otherwise writes it as
// B-encoded words split on rune boundaries. Every word is encoded, because the space a
// fold leaves between two encoded words is dropped on decoding but kept next to plain text.
func mailEncodeSubject(subject string) string {
	if mime.BEncoding.Encode("utf-8", subject) == subject {
		return subject
	}
	var words []string
	for len(subject) > 0 {
		end := 0
		for _, r := range subject {
			if end+utf8.RuneLen(r) > mailSubjectChunk {
				break
			}
			end += utf8.RuneLen(r)
		}
		words = append(words, "=?utf-8?b?"+base64.StdEncoding.EncodeToString([]byte(subject[:end]))+"?=")
		subject = subject[end:]
	}
	return strings.Join(words, " ")
}

// mailAccount is true when the address is stored with a key that may send mail
func (connect *calendarConnect) mailAccount(email string) (bool, error) {
	store, err := connect.load()
	if err != nil {
		return false, err
	}
	for _, account := range store.Accounts {
		if _, ok := connect.app(account.ClientID); ok && strings.EqualFold(account.Email, email) && account.hasMail() {
			return true, nil
		}
	}
	return false, nil
}

func randomHex() string {
	buf := make([]byte, 16)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

type smtpMailSender struct {
	addr, user, password string
}

func (s *smtpMailSender) sendMail(ctx context.Context, from string, recipients []string, message []byte) error {
	host, _, _ := net.SplitHostPort(s.addr)
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}}
	conn, err := dialer.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("dialing: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return err
	}
	defer client.Close()
	if err := client.Auth(smtp.PlainAuth("", s.user, s.password, host)); err != nil {
		return fmt.Errorf("logging in: %w", err)
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, to := range recipients {
		if err := client.Rcpt(to); err != nil {
			return fmt.Errorf("recipient %s: %w", to, err)
		}
	}
	data, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := data.Write(message); err != nil {
		return err
	}
	if err := data.Close(); err != nil {
		return err
	}
	// The message is accepted; a dropped goodbye must not make n8n send it again
	client.Quit()
	return nil
}

// replyHeaders reads what a reply needs from a message found by search, by its folder:uid id
func (s *imapMailSearcher) replyHeaders(ctx context.Context, id string) (mailReplyHeaders, error) {
	sep := strings.LastIndex(id, ":")
	uid, err := strconv.ParseUint(id[sep+1:], 10, 32)
	if sep < 1 || err != nil || uid == 0 {
		return mailReplyHeaders{}, errMailNoOriginal
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: s.tlsConfig}
	conn, err := dialer.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return mailReplyHeaders{}, fmt.Errorf("dialing: %w", err)
	}
	client := imapclient.New(conn, nil)
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	defer client.Close()
	if err := client.Login(s.user, s.password).Wait(); err != nil {
		return mailReplyHeaders{}, fmt.Errorf("logging in: %w", err)
	}
	if _, err := client.Select(id[:sep], &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return mailReplyHeaders{}, fmt.Errorf("opening %s: %w", id[:sep], err)
	}
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true,
		HeaderFields: []string{"Message-ID", "References", "Subject"}}
	fetched, err := client.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{
		UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return mailReplyHeaders{}, err
	}
	if len(fetched) == 0 {
		return mailReplyHeaders{}, errMailNoOriginal
	}
	raw, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(fetched[0].FindBodySection(section)))).ReadMIMEHeader()
	if err != nil && raw == nil {
		return mailReplyHeaders{}, err
	}
	subject, _ := new(mime.WordDecoder).DecodeHeader(raw.Get("Subject"))
	return mailReplyHeaders{messageID: raw.Get("Message-Id"), references: raw.Get("References"), subject: subject}, nil
}
