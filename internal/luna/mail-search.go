package luna

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
)

// Read-only search over one IMAP mailbox (Dor's Yahoo address) for the assistant.
// Folders are opened with EXAMINE and bodies fetched with BODY.PEEK, so nothing is
// marked read and nothing is ever written back.

const (
	mailDefaultIMAPAddr = "imap.mail.yahoo.com:993"
	mailBodyCap         = 4000
	mailSnippetCap      = 200
	mailFetchCap        = 256 << 10
	mailSearchWindow    = 2 * 365 * 24 * time.Hour
	mailSearchTimeout   = 30 * time.Second
)

type mailMessage struct {
	ID       string    `json:"id"`
	Date     time.Time `json:"date"`
	From     string    `json:"from"`
	Subject  string    `json:"subject"`
	Snippet  string    `json:"snippet"`
	BodyText string    `json:"body_text"`
}

type mailSearcher interface {
	search(ctx context.Context, words []string, since time.Time, limit int) ([]mailMessage, error)
}

// Returns nil, and the route stays unmounted, unless the mailbox and the API token are all set
func newMailSearchHandlerFromEnv() http.Handler {
	user := os.Getenv("LUNA_YMAIL_USER")
	password := os.Getenv("LUNA_YMAIL_APP_PASSWORD")
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	if user == "" || password == "" || token == "" {
		return nil
	}
	addr := cmp.Or(os.Getenv("LUNA_YMAIL_IMAP_ADDR"), mailDefaultIMAPAddr)
	slog.Info("Mail search enabled", "imap", addr)
	return newMailSearchHandler(&imapMailSearcher{addr: addr, user: user, password: password}, token)
}

func newMailSearchHandler(searcher mailSearcher, token string) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		words := strings.Fields(r.URL.Query().Get("q"))
		if len(words) == 0 || len(words) > 10 {
			http.Error(w, "q needs 1 to 10 words", http.StatusBadRequest)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 {
			limit = 10
		}

		ctx, cancel := context.WithTimeout(r.Context(), mailSearchTimeout)
		defer cancel()
		messages, err := searcher.search(ctx, words, time.Now().Add(-mailSearchWindow), min(limit, 50))
		if err != nil {
			slog.Error("Mail search failed", "error", err)
			http.Error(w, "mail search failed", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(append([]mailMessage{}, messages...))
	})
}

type imapMailSearcher struct {
	addr, user, password string
	// nil in production; tests trust their own certificate
	tlsConfig *tls.Config
	mu        sync.Mutex
}

func (s *imapMailSearcher) search(ctx context.Context, words []string, since time.Time, limit int) ([]mailMessage, error) {
	// One session at a time, so a retrying caller cannot pile up logins on the app password
	s.mu.Lock()
	defer s.mu.Unlock()

	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: s.tlsConfig}
	conn, err := dialer.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, fmt.Errorf("dialing: %w", err)
	}
	client := imapclient.New(conn, nil)
	// Closing the connection is the only way to cut a command short
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	defer client.Close()

	if err := client.Login(s.user, s.password).Wait(); err != nil {
		return nil, fmt.Errorf("logging in: %w", err)
	}

	folders := []string{"INBOX"}
	list, err := client.List("", "*", nil).Collect()
	if err != nil {
		return nil, fmt.Errorf("listing folders: %w", err)
	}
	for _, mbox := range list {
		if mbox.Mailbox != "INBOX" && (slices.Contains(mbox.Attrs, imap.MailboxAttrArchive) ||
			slices.Contains(mbox.Attrs, imap.MailboxAttrAll) || strings.EqualFold(mbox.Mailbox, "Archive")) {
			folders = append(folders, mbox.Mailbox)
		}
	}

	criteria := &imap.SearchCriteria{Since: since, Text: words}
	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: mailFetchCap}}
	var messages []mailMessage
	var failed []error
	for _, folder := range folders {
		found, err := searchMailFolder(client, folder, criteria, section, limit)
		if err != nil {
			// A cancelled or dropped search is not a broken folder: report it
			if ctx.Err() != nil {
				client.Logout().Wait()
				return nil, fmt.Errorf("searching %s: %w", folder, ctx.Err())
			}
			// One broken folder should not hide hits from the others
			slog.Warn("Mail search skipped a folder", "folder", folder, "error", err)
			failed = append(failed, err)
			continue
		}
		messages = append(messages, found...)
	}
	if len(failed) == len(folders) {
		client.Logout().Wait()
		return nil, errors.Join(failed...)
	}
	client.Logout().Wait()

	slices.SortStableFunc(messages, func(a, b mailMessage) int { return b.Date.Compare(a.Date) })
	if len(messages) > limit {
		messages = messages[:limit]
	}
	return messages, nil
}

func searchMailFolder(client *imapclient.Client, folder string, criteria *imap.SearchCriteria,
	section *imap.FetchItemBodySection, limit int) ([]mailMessage, error) {
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, fmt.Errorf("examining %s: %w", folder, err)
	}
	found, err := client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("searching %s: %w", folder, err)
	}
	uids := found.AllUIDs()
	if len(uids) == 0 {
		return nil, nil
	}
	// UIDs grow with arrival, so the highest ones are the newest
	slices.Sort(uids)
	uids = uids[max(0, len(uids)-limit):]

	fetched, err := client.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID: true, Envelope: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetching from %s: %w", folder, err)
	}
	messages := make([]mailMessage, 0, len(fetched))
	for _, msg := range fetched {
		messages = append(messages, mailMessageFrom(folder, msg, msg.FindBodySection(section)))
	}
	return messages, nil
}

func mailMessageFrom(folder string, msg *imapclient.FetchMessageBuffer, raw []byte) mailMessage {
	out := mailMessage{ID: folder + ":" + strconv.FormatUint(uint64(msg.UID), 10), Date: msg.InternalDate}
	if env := msg.Envelope; env != nil {
		out.Subject = env.Subject
		if !env.Date.IsZero() {
			out.Date = env.Date
		}
		if len(env.From) > 0 {
			out.From = (&mail.Address{Name: env.From[0].Name, Address: env.From[0].Addr()}).String()
		}
	}
	out.BodyText = truncateRunes(mailBodyText(raw), mailBodyCap)
	out.Snippet = truncateRunes(out.BodyText, mailSnippetCap)
	return out
}

// Plain text of a raw message: the first text/plain part, else the first text/html part
// reduced to its text. A message cut off by the fetch cap gives what was read.
func mailBodyText(raw []byte) string {
	// An unknown charset still yields the part, undecoded
	reader, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return ""
	}
	var htmlText string
	for {
		part, err := reader.NextPart()
		if err != nil && (part == nil || !message.IsUnknownCharset(err)) {
			break
		}
		header, ok := part.Header.(*mail.InlineHeader)
		if !ok {
			continue
		}
		mediaType, _, _ := header.ContentType()
		body, _ := io.ReadAll(io.LimitReader(part.Body, mailFetchCap))
		switch {
		case (mediaType == "text/plain" || mediaType == "") && len(bytes.TrimSpace(body)) > 0:
			return collapseSpace(string(body))
		case mediaType == "text/html" && htmlText == "":
			htmlText = htmlToText(body)
		}
	}
	return htmlText
}

func htmlToText(body []byte) string {
	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return ""
	}
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style" || n.Data == "head") {
			return
		}
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
			sb.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return collapseSpace(sb.String())
}

// Squeezes runs of spaces and drops blank lines, keeping the line breaks
func collapseSpace(s string) string {
	var lines []string
	for line := range strings.Lines(s) {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
