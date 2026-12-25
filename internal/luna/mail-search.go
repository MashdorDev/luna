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

// Read-only search for the assistant over every connected Google account with mail
// access (Gmail API) and Dor's Yahoo address (IMAP). IMAP folders are opened with
// EXAMINE and bodies fetched with BODY.PEEK, so nothing is marked read by a search;
// only POST /api/mail/read (mail-read.go) changes read state.

const (
	mailDefaultIMAPAddr = "imap.mail.yahoo.com:993"
	mailBodyCap         = 4000
	mailSnippetCap      = 200
	mailFetchCap        = 256 << 10
	mailSearchWindow    = 2 * 365 * 24 * time.Hour
	mailSearchTimeout   = 30 * time.Second
	mailAccountTimeout  = 20 * time.Second
	// How far offset and limit together reach; each account reads this many hits
	mailSearchDepth = 200
	// Yahoo takes about a quarter second per message body, whatever the partial size, and
	// serves one session's commands in turn, so a search works over a few sessions: 51
	// bodies took 12 s on one and about 6 s over 5 (LUNA-19)
	mailFetchSessions = 5
	mailFetchBatch    = 4
)

type mailMessage struct {
	Account  string    `json:"account"`
	ID       string    `json:"id"`
	ThreadID string    `json:"thread_id"`
	Date     time.Time `json:"date"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Subject  string    `json:"subject"`
	Unread   bool      `json:"unread"`
	Snippet  string    `json:"snippet"`
	BodyText string    `json:"body_text"`
	// Gmail only: the newest message in the thread was sent from this account
	DorRepliedLast *bool `json:"dor_replied_last,omitempty"`
	// Gmail only, when Dor wrote last: what he wrote, so Sol can tell Dor and follow up on it
	DorLastSnippet string     `json:"dor_last_snippet,omitempty"`
	DorLastDate    *time.Time `json:"dor_last_date,omitempty"`
	// Only GET /api/mail/message shows these, so search results keep their shape
	attachments []mailAttachment
	// IMAP search: the body was fetched
	bodyFetched bool
}

// A search as Sol sends it: the Gmail query, plus what IMAP can use of it
type mailQuery struct {
	raw   string
	words []string
	// The query had OR, so IMAP matches any of the words rather than all of them
	anyWord bool
	unread  bool
	since   time.Time
	// Zero for no end; IMAP BEFORE, like Gmail's before:, leaves that day out
	before time.Time
	// How many of the newest hits each account returns
	limit int
}

type mailSearcher interface {
	search(ctx context.Context, query mailQuery) ([]mailMessage, error)
	// One message by the id search gave it, or errMailNotFound
	message(ctx context.Context, id string) (mailMessage, error)
	// One attachment's bytes, read only, or errMailNotFound or errMailAttachmentTooLarge
	attachment(ctx context.Context, id, attachmentID string) (mailAttachment, []byte, error)
}

var errMailNotFound = errors.New("no such message")

type mailSource struct {
	account  string
	searcher mailSearcher
}

// Lists the mailboxes to search, and the connected accounts that have no mail access
type mailSourceList func() (sources []mailSource, skipped []string, err error)

type mailAccountError struct {
	Account string `json:"account"`
	Error   string `json:"error"`
}

type mailSearchResponse struct {
	Results []mailMessage      `json:"results"`
	Errors  []mailAccountError `json:"errors"`
	Skipped []string           `json:"skipped"`
	// The offset of the next page, when there are more results
	Next int `json:"next,omitempty"`
}

// Returns nil, and the route stays unmounted, without the API token or any mailbox
func newMailSearchHandlerFromEnv(connect *calendarConnect) http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	user := os.Getenv("LUNA_YMAIL_USER")
	password := os.Getenv("LUNA_YMAIL_APP_PASSWORD")
	var static []mailSource
	if user != "" && password != "" {
		addr := cmp.Or(os.Getenv("LUNA_YMAIL_IMAP_ADDR"), mailDefaultIMAPAddr)
		static = append(static, mailSource{account: user, searcher: &imapMailSearcher{addr: addr, user: user, password: password}})
	}
	if token == "" || (static == nil && connect == nil) {
		return nil
	}
	slog.Info("Mail search enabled", "imap", user != "" && password != "", "google", connect != nil)
	list := func() ([]mailSource, []string, error) {
		if connect == nil {
			return static, nil, nil
		}
		google, skipped, err := connect.mailSources()
		return append(slices.Clone(static), google...), skipped, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /api/mail/search", newMailSearchHandler(token, list))
	mux.Handle("GET /api/mail/message", newMailMessageHandler(token, list))
	mux.Handle("GET /api/mail/attachment", newMailAttachmentHandler(token, list))
	mux.Handle("POST /api/mail/read", newMailReadHandler(token, list))
	return mux
}

// Wraps a mail handler in the assistant's bearer token check
func mailAuth(token string, next http.HandlerFunc) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	})
}

// GET ?account=&id= gives one message, with the fields of a search result and its attachments
func newMailMessageHandler(token string, list mailSourceList) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		account, id := r.URL.Query().Get("account"), r.URL.Query().Get("id")
		if account == "" || id == "" {
			http.Error(w, "account and id are required", http.StatusBadRequest)
			return
		}
		sources, _, err := list()
		index := slices.IndexFunc(sources, func(s mailSource) bool { return strings.EqualFold(s.account, account) })
		if index < 0 {
			if err != nil {
				slog.Error("Connected mail accounts could not be read", "error", err)
				http.Error(w, "connected accounts unreadable", http.StatusBadGateway)
				return
			}
			http.Error(w, "no such mailbox", http.StatusNotFound)
			return
		}
		source := sources[index]
		ctx, cancel := context.WithTimeout(r.Context(), mailAccountTimeout)
		defer cancel()
		message, err := source.searcher.message(ctx, id)
		if errors.Is(err, errMailNotFound) {
			http.Error(w, "no such message", http.StatusNotFound)
			return
		}
		if err != nil {
			slog.Error("Mail read failed", "account", source.account, "error", err)
			http.Error(w, "mail read failed", http.StatusBadGateway)
			return
		}
		message.Account = source.account
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		attachments := message.attachments
		if attachments == nil {
			attachments = []mailAttachment{}
		}
		json.NewEncoder(w).Encode(struct {
			mailMessage
			Attachments []mailAttachment `json:"attachments"`
		}{message, attachments})
	})
}

func newMailSearchHandler(token string, list mailSourceList) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		query, ok := parseMailQuery(r.URL.Query().Get("q"), time.Now())
		if !ok {
			http.Error(w, "q needs 1 to 20 terms", http.StatusBadRequest)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 {
			limit = 10
		}
		limit = min(limit, 50)
		offset := 0
		if raw := r.URL.Query().Get("offset"); raw != "" {
			if offset, err = strconv.Atoi(raw); err != nil || offset < 0 || offset+limit > mailSearchDepth {
				http.Error(w, fmt.Sprintf("offset must be 0 to %d less the limit", mailSearchDepth), http.StatusBadRequest)
				return
			}
		}
		// One hit past the page tells whether another page exists
		query.limit = offset + limit + 1

		response := mailSearchResponse{Results: []mailMessage{}, Errors: []mailAccountError{}, Skipped: []string{}}
		sources, skipped, err := list()
		if err != nil {
			slog.Error("Connected mail accounts could not be read", "error", err)
			response.Errors = append(response.Errors, mailAccountError{Account: "google", Error: "connected accounts unreadable"})
		}
		if account := r.URL.Query().Get("account"); account != "" {
			sources = slices.DeleteFunc(sources, func(s mailSource) bool { return !strings.EqualFold(s.account, account) })
			skipped = slices.DeleteFunc(skipped, func(s string) bool { return !strings.EqualFold(s, account) })
			if len(sources) == 0 && len(skipped) == 0 && err == nil {
				http.Error(w, "no such mailbox", http.StatusNotFound)
				return
			}
		}
		response.Skipped = append(response.Skipped, skipped...)

		ctx, cancel := context.WithTimeout(r.Context(), mailSearchTimeout)
		defer cancel()
		found := make([][]mailMessage, len(sources))
		failed := make([]error, len(sources))
		var wg sync.WaitGroup
		for i, source := range sources {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(ctx, mailAccountTimeout)
				defer cancel()
				found[i], failed[i] = source.searcher.search(ctx, query)
				if failed[i] != nil && ctx.Err() != nil {
					failed[i] = fmt.Errorf("%w: %w", ctx.Err(), failed[i])
				}
			}()
		}
		wg.Wait()

		failures := 0
		for i, source := range sources {
			if err := failed[i]; err != nil {
				// One bad account never fails the search; the detail stays in the log
				slog.Error("Mail search failed", "account", source.account, "error", err)
				reason := "search failed"
				if errors.Is(err, context.DeadlineExceeded) {
					reason = "timed out"
				}
				response.Errors = append(response.Errors, mailAccountError{Account: source.account, Error: reason})
				failures++
				continue
			}
			for _, message := range found[i] {
				message.Account = source.account
				response.Results = append(response.Results, message)
			}
		}
		if len(sources) > 0 && failures == len(sources) {
			http.Error(w, "mail search failed", http.StatusBadGateway)
			return
		}
		slices.SortStableFunc(response.Results, func(a, b mailMessage) int { return b.Date.Compare(a.Date) })
		if len(response.Results) > offset+limit {
			response.Next = offset + limit
		}
		response.Results = response.Results[min(len(response.Results), offset):min(len(response.Results), offset+limit)]

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(response)
	})
}

// Splits a Gmail query into what IMAP can use: the plain words, from:, to: and
// subject: values as words, newer_than: or after: as the SINCE date, and older_than: or
// before: as the BEFORE date. Other
// operators only reach Gmail, apart from is:unread. With OR anywhere, IMAP matches any word.
func parseMailQuery(raw string, now time.Time) (mailQuery, bool) {
	fields := strings.Fields(raw)
	if len(fields) == 0 || len(fields) > 20 {
		return mailQuery{}, false
	}
	query := mailQuery{raw: raw}
	addWords := func(s string) {
		for word := range strings.FieldsFuncSeq(s, func(r rune) bool { return strings.ContainsRune(`"(){}`, r) }) {
			query.words = append(query.words, word)
		}
	}
	setSince := func(t time.Time) {
		if t.After(query.since) {
			query.since = t
		}
	}
	setBefore := func(t time.Time) {
		if query.before.IsZero() || t.Before(query.before) {
			query.before = t
		}
	}
	for _, field := range fields {
		if field == "OR" {
			query.anyWord = true
		}
		if strings.HasPrefix(field, "-") || field == "OR" || field == "AND" {
			continue
		}
		key, value, isOperator := strings.Cut(strings.TrimLeft(field, "("), ":")
		key = strings.ToLower(key)
		if !isOperator || strings.Trim(key, "abcdefghijklmnopqrstuvwxyz_") != "" {
			addWords(field)
			continue
		}
		switch key {
		case "from", "to", "cc", "subject":
			addWords(value)
		case "is":
			query.unread = query.unread || strings.EqualFold(value, "unread")
		case "newer_than", "older_than":
			value = strings.Trim(value, `"()`)
			n, err := strconv.Atoi(value[:max(0, len(value)-1)])
			if err != nil || n < 0 {
				continue
			}
			var t time.Time
			switch value[len(value)-1] {
			case 'd':
				t = now.AddDate(0, 0, -n)
			case 'm':
				t = now.AddDate(0, -n, 0)
			case 'y':
				t = now.AddDate(-n, 0, 0)
			default:
				continue
			}
			if key == "newer_than" {
				setSince(t)
			} else {
				setBefore(t)
			}
		case "after", "before":
			value = strings.ReplaceAll(strings.Trim(value, `"()`), "-", "/")
			t, err := time.ParseInLocation("2006/1/2", value, now.Location())
			if err != nil {
				continue
			}
			if key == "after" {
				setSince(t)
			} else {
				setBefore(t)
			}
		}
	}
	if query.since.IsZero() {
		// The default window ends at before:, so an old before: still finds mail
		end := now
		if !query.before.IsZero() && query.before.Before(now) {
			end = query.before
		}
		query.since = end.Add(-mailSearchWindow)
	}
	return query, true
}

type imapMailSearcher struct {
	addr, user, password string
	// nil in production; tests trust their own certificate
	tlsConfig *tls.Config
}

// Yahoo limits IMAP sessions per account, and search, read and send each build their
// own searcher, so the lock is per account rather than per searcher
var mailIMAPLocks sync.Map // lowercased user -> *sync.Mutex

// Holds the account's IMAP sessions (one, or up to mailFetchSessions for a search)
// until the returned func runs
func (s *imapMailSearcher) lock() (unlock func()) {
	held, _ := mailIMAPLocks.LoadOrStore(strings.ToLower(s.user), &sync.Mutex{})
	mu := held.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Logs in for one command; the caller holds s.lock and calls done when finished
func (s *imapMailSearcher) login(ctx context.Context) (client *imapclient.Client, done func(), err error) {
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: s.tlsConfig}
	conn, err := dialer.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, nil, fmt.Errorf("dialing: %w", err)
	}
	client = imapclient.New(conn, nil)
	// Closing the connection is the only way to cut a command short
	stop := context.AfterFunc(ctx, func() { client.Close() })
	done = func() {
		stop()
		client.Close()
	}
	if err := client.Login(s.user, s.password).Wait(); err != nil {
		done()
		return nil, nil, fmt.Errorf("logging in: %w", err)
	}
	return client, done, nil
}

// Reads one message by the folder:uid id that search gives, with EXAMINE and BODY.PEEK
func (s *imapMailSearcher) message(ctx context.Context, id string) (mailMessage, error) {
	folder, uid, ok := parseIMAPMailID(id)
	if !ok {
		return mailMessage{}, errMailNotFound
	}
	defer s.lock()()
	client, done, err := s.login(ctx)
	if err != nil {
		return mailMessage{}, err
	}
	defer done()
	defer func() { client.Logout().Wait() }()

	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		var refused *imap.Error
		// A missing folder is NO with NONEXISTENT or no code; UNAVAILABLE and the rest are failures
		if errors.As(err, &refused) && refused.Type == imap.StatusResponseTypeNo &&
			(refused.Code == "" || refused.Code == imap.ResponseCodeNonExistent) {
			return mailMessage{}, errMailNotFound
		}
		return mailMessage{}, fmt.Errorf("examining %s: %w", folder, err)
	}
	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: mailFetchCap}}
	messages, err := fetchMailFolder(client, folder, []imap.UID{imap.UID(uid)}, section, true)
	if err != nil {
		return mailMessage{}, err
	}
	if len(messages) == 0 {
		return mailMessage{}, errMailNotFound
	}
	return messages[0], nil
}

func (s *imapMailSearcher) search(ctx context.Context, query mailQuery) ([]mailMessage, error) {
	limit := query.limit
	// One search at a time, so a retrying caller cannot pile up logins on the app password
	defer s.lock()()
	client, done, err := s.login(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// The extra sessions log in while the first lists folders; one that cannot log in
	// leaves its share of the work to the others
	sessions := []*imapSession{{client: client}}
	var mu sync.Mutex
	var opening sync.WaitGroup
	for range mailFetchSessions - 1 {
		opening.Add(1)
		go func() {
			defer opening.Done()
			extra, done, err := s.login(ctx)
			if err != nil {
				slog.Warn("Mail search runs on fewer IMAP sessions", "error", err)
				return
			}
			mu.Lock()
			sessions = append(sessions, &imapSession{client: extra, done: done})
			mu.Unlock()
		}()
	}
	defer func() {
		opening.Wait()
		var closing sync.WaitGroup
		for _, session := range sessions {
			closing.Add(1)
			go func() {
				defer closing.Done()
				session.client.Logout().Wait()
				if session.done != nil {
					session.done()
				}
			}()
		}
		closing.Wait()
	}()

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

	criteria := &imap.SearchCriteria{Since: query.since, Before: query.before, Text: query.words}
	if query.anyWord && len(query.words) > 1 {
		criteria.Text = nil
		anyOf := imap.SearchCriteria{Text: query.words[:1]}
		for _, word := range query.words[1:] {
			anyOf = imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{anyOf, {Text: []string{word}}}}}
		}
		criteria.And(&anyOf)
	}
	if query.unread {
		criteria.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	opening.Wait()

	// Folders are searched side by side, and for envelopes only: Yahoo takes about a
	// quarter second per message body, so bodies are read only for the hits kept
	found := make([][]mailMessage, len(folders))
	failed := make([]error, len(folders))
	onSessions(sessions, len(folders), func(session *imapSession, i int) error {
		found[i], failed[i] = searchMailFolder(session, folders[i], criteria, limit)
		return nil
	})
	var messages []mailMessage
	failures := 0
	for i, folder := range folders {
		if err := failed[i]; err != nil {
			// A cancelled or dropped search is not a broken folder: report it
			if ctx.Err() != nil {
				return nil, fmt.Errorf("searching %s: %w", folder, ctx.Err())
			}
			// One broken folder should not hide hits from the others
			slog.Warn("Mail search skipped a folder", "folder", folder, "error", err)
			failures++
			continue
		}
		messages = append(messages, found[i]...)
	}
	if failures == len(folders) {
		return nil, errors.Join(failed...)
	}

	slices.SortStableFunc(messages, func(a, b mailMessage) int { return b.Date.Compare(a.Date) })
	if len(messages) > limit {
		messages = messages[:limit]
	}
	if err := fetchMailBodies(sessions, messages); err != nil {
		if ctx.Err() != nil || len(messages) > 0 && !slices.ContainsFunc(messages, func(m mailMessage) bool { return m.bodyFetched }) {
			return nil, errors.Join(ctx.Err(), err)
		}
		// A session that broke left its batch without bodies; the hits still count
		slog.Warn("Mail search left some bodies unread", "error", err)
	}
	return messages, nil
}

// One logged-in IMAP session of a search, and the folder it has open
type imapSession struct {
	client   *imapclient.Client
	done     func()
	examined string
}

// Opens folder read-only unless the session already has it open
func (s *imapSession) examine(folder string) error {
	if s.examined == folder {
		return nil
	}
	s.examined = ""
	if _, err := s.client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return fmt.Errorf("examining %s: %w", folder, err)
	}
	s.examined = folder
	return nil
}

// Runs jobs 0 to n-1 over the sessions, each session taking the next job when it is
// free; a session stops at its first error, which is returned with the others
func onSessions(sessions []*imapSession, n int, job func(session *imapSession, i int) error) error {
	next := make(chan int, n)
	for i := range n {
		next <- i
	}
	close(next)
	errs := make([]error, len(sessions))
	var wg sync.WaitGroup
	for k, session := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if errs[k] = job(session, i); errs[k] != nil {
					return
				}
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Fills in the body text of the messages, mailFetchBatch uids to a fetch. A session
// stops at its first failure and the others take the batches left.
func fetchMailBodies(sessions []*imapSession, messages []mailMessage) error {
	type batch struct {
		folder string
		uids   []imap.UID
	}
	byFolder := map[string][]imap.UID{}
	var folders []string
	index := map[string]int{}
	for i, msg := range messages {
		folder, uid, _ := parseIMAPMailID(msg.ID)
		if _, ok := byFolder[folder]; !ok {
			folders = append(folders, folder)
		}
		byFolder[folder] = append(byFolder[folder], imap.UID(uid))
		index[msg.ID] = i
	}
	var batches []batch
	for _, folder := range folders {
		for uids := range slices.Chunk(byFolder[folder], mailFetchBatch) {
			batches = append(batches, batch{folder, uids})
		}
	}

	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: mailFetchCap}}
	var mu sync.Mutex
	return onSessions(sessions, len(batches), func(session *imapSession, i int) error {
		b := batches[i]
		if err := session.examine(b.folder); err != nil {
			return err
		}
		fetched, err := session.client.Fetch(imap.UIDSetNum(b.uids...), &imap.FetchOptions{
			UID: true, BodySection: []*imap.FetchItemBodySection{section},
		}).Collect()
		if err != nil {
			return fmt.Errorf("fetching from %s: %w", b.folder, err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, msg := range fetched {
			message := &messages[index[b.folder+":"+strconv.FormatUint(uint64(msg.UID), 10)]]
			message.setBody(msg.FindBodySection(section))
			message.bodyFetched = true
		}
		return nil
	})
}

// Searches one folder and fetches the envelopes, without bodies, of its newest limit hits
func searchMailFolder(session *imapSession, folder string, criteria *imap.SearchCriteria, limit int) ([]mailMessage, error) {
	if err := session.examine(folder); err != nil {
		return nil, err
	}
	client := session.client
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
	return fetchMailFolder(client, folder, uids, nil, false)
}

// Fetches the given uids from the folder already examined, with their bodies when
// section is set and their attachments if asked
func fetchMailFolder(client *imapclient.Client, folder string, uids []imap.UID, section *imap.FetchItemBodySection, attachments bool) ([]mailMessage, error) {
	options := &imap.FetchOptions{UID: true, Envelope: true, Flags: true, InternalDate: true}
	if section != nil {
		options.BodySection = []*imap.FetchItemBodySection{section}
	}
	if attachments {
		options.BodyStructure = &imap.FetchItemBodyStructure{Extended: true}
	}
	fetched, err := client.Fetch(imap.UIDSetNum(uids...), options).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetching from %s: %w", folder, err)
	}
	messages := make([]mailMessage, 0, len(fetched))
	for _, msg := range fetched {
		out := mailMessageFrom(folder, msg)
		if section != nil {
			out.setBody(msg.FindBodySection(section))
		}
		messages = append(messages, out)
	}
	return messages, nil
}

// Body text and snippet from the raw message, or its first mailFetchCap bytes
func (m *mailMessage) setBody(raw []byte) {
	m.BodyText = truncateRunes(mailBodyText(raw), mailBodyCap)
	m.Snippet = truncateRunes(m.BodyText, mailSnippetCap)
}

// Everything but the body, which setBody adds
func mailMessageFrom(folder string, msg *imapclient.FetchMessageBuffer) mailMessage {
	out := mailMessage{ID: folder + ":" + strconv.FormatUint(uint64(msg.UID), 10), Date: msg.InternalDate,
		Unread: !slices.Contains(msg.Flags, imap.FlagSeen)}
	if env := msg.Envelope; env != nil {
		out.Subject = env.Subject
		if !env.Date.IsZero() {
			out.Date = env.Date
		}
		if len(env.From) > 0 {
			out.From = (&mail.Address{Name: env.From[0].Name, Address: env.From[0].Addr()}).String()
		}
		to := make([]string, 0, len(env.To))
		for _, address := range env.To {
			to = append(to, (&mail.Address{Name: address.Name, Address: address.Addr()}).String())
		}
		out.To = strings.Join(to, ", ")
	}
	out.attachments = imapAttachments(msg.BodyStructure)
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
