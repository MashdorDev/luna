package luna

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"golang.org/x/net/html"
)

var mailGmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me"

// Gmail calls in flight per account, shared by every search running on it
const mailGmailParallel = 8

// Gmail counts quota units per user per minute: a list or message read costs 5 and a
// thread read 10, so a 50-message search costs about 600 and the third one inside a
// minute got "403 rateLimitExceeded". Reads are cached so repeat searches cost a list.
// A message's content never changes; its unread state and the thread's newest sender
// come from the thread read, which is kept for a minute.
const (
	mailGmailMessageTTL = 10 * time.Minute
	mailGmailThreadTTL  = time.Minute
)

var (
	mailGmailMessages = newGmailCache[mailMessage]()
	mailGmailThreads  = newGmailCache[gmailThread]()
)

// Values per account and Gmail id, each until its own expiry
type gmailCache[T any] struct {
	mu      sync.Mutex
	entries map[string]gmailCached[T]
}

type gmailCached[T any] struct {
	value T
	until time.Time
}

func newGmailCache[T any]() *gmailCache[T] {
	return &gmailCache[T]{entries: map[string]gmailCached[T]{}}
}

func (c *gmailCache[T]) get(account, id string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[strings.ToLower(account)+"/"+id]
	if !ok || time.Now().After(entry.until) {
		var zero T
		return zero, false
	}
	return entry.value, true
}

func (c *gmailCache[T]) put(account, id string, value T, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, entry := range c.entries {
		if now.After(entry.until) {
			delete(c.entries, key)
		}
	}
	c.entries[strings.ToLower(account)+"/"+id] = gmailCached[T]{value: value, until: now.Add(ttl)}
}

// Changes a live entry in place, keeping its expiry
func (c *gmailCache[T]) update(account, id string, change func(*T)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := strings.ToLower(account) + "/" + id
	if entry, ok := c.entries[key]; ok && !time.Now().After(entry.until) {
		change(&entry.value)
		c.entries[key] = entry
	}
}

// Forgets every entry of one account
func (c *gmailCache[T]) dropAccount(account string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := strings.ToLower(account) + "/"
	for key := range c.entries {
		if strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
		}
	}
}

// How long to wait before the one retry of a rate-limited call, unless Google says
var mailGmailBackoff = time.Second

// The longest Retry-After honored before giving up on the retry
const mailGmailMaxBackoff = 5 * time.Second

var mailGmailSlots sync.Map // lowercased account -> chan struct{}

func gmailAccountSlots(account string) chan struct{} {
	slots, _ := mailGmailSlots.LoadOrStore(strings.ToLower(account), make(chan struct{}, mailGmailParallel))
	return slots.(chan struct{})
}

// One Google account searched through the Gmail API with the full Gmail query
type gmailSearcher struct {
	account string
	// The key may change labels, needed to mark mail read
	modify bool
	token  func(ctx context.Context) (string, error)
}

// A Gmail API error with Google's own reason and message from the response body
type gmailError struct {
	status     int
	reason     string
	message    string
	retryAfter time.Duration
}

func (e *gmailError) Error() string {
	text := fmt.Sprintf("HTTP %d", e.status)
	if e.reason != "" {
		text += " " + e.reason
	}
	if e.message != "" {
		text += ": " + e.message
	}
	return text
}

// rateLimited is true for the errors Gmail returns when a user's quota is used up
func (e *gmailError) rateLimited() bool {
	return e.status == http.StatusTooManyRequests ||
		(e.status == http.StatusForbidden && (e.reason == "rateLimitExceeded" || e.reason == "userRateLimitExceeded"))
}

func gmailFetch(request *http.Request) (gjson.Result, error) {
	response, err := cockpitHTTPClient.Do(request)
	if err != nil {
		return gjson.Result{}, err
	}
	defer response.Body.Close()
	// Room for a 25 MB attachment, which comes base64 in JSON
	body, err := io.ReadAll(io.LimitReader(response.Body, 40<<20))
	if err != nil {
		return gjson.Result{}, err
	}
	if response.StatusCode != http.StatusOK {
		return gjson.Result{}, gmailErrorFrom(response, body)
	}
	if !gjson.ValidBytes(body) {
		return gjson.Result{}, errors.New("invalid JSON")
	}
	return gjson.ParseBytes(body), nil
}

func gmailErrorFrom(response *http.Response, body []byte) *gmailError {
	data := gjson.ParseBytes(body)
	failure := &gmailError{
		status:  response.StatusCode,
		reason:  cmp.Or(data.Get("error.errors.0.reason").String(), data.Get("error.status").String()),
		message: truncateRunes(data.Get("error.message").String(), 200),
	}
	if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && seconds >= 0 {
		failure.retryAfter = time.Duration(seconds) * time.Second
	}
	return failure
}

// mailSources lists the connected Google accounts with mail access, and those without it
func (connect *calendarConnect) mailSources() (sources []mailSource, skipped []string, err error) {
	store, err := connect.load()
	if err != nil {
		return nil, nil, err
	}
	var order []string
	hasMail, modify := map[string]bool{}, map[string]bool{}
	for _, account := range store.Accounts {
		if _, ok := connect.app(account.ClientID); !ok {
			continue
		}
		key := strings.ToLower(account.Email)
		if _, seen := hasMail[key]; !seen {
			order = append(order, account.Email)
		}
		hasMail[key] = hasMail[key] || account.hasMail()
		modify[key] = modify[key] || account.canModifyMail()
	}
	for _, email := range order {
		if !hasMail[strings.ToLower(email)] {
			skipped = append(skipped, email)
			continue
		}
		sources = append(sources, mailSource{account: email, searcher: &gmailSearcher{account: email, modify: modify[strings.ToLower(email)], token: func(ctx context.Context) (string, error) {
			token, _, err := connect.accessToken(ctx, email)
			return token, err
		}}})
	}
	return sources, skipped, nil
}

// A Gmail GET for one request's work, within the account's slots, retried once if rate limited
func (s *gmailSearcher) getter(ctx context.Context, token string) func(path string, params url.Values) (gjson.Result, error) {
	slots := gmailAccountSlots(s.account)
	fetch := func(path string, params url.Values) (gjson.Result, error) {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return gjson.Result{}, ctx.Err()
		}
		defer func() { <-slots }()
		request, err := http.NewRequestWithContext(ctx, "GET", mailGmailAPI+path+"?"+params.Encode(), nil)
		if err != nil {
			return gjson.Result{}, err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		return gmailFetch(request)
	}
	// A rate-limited call is tried once more after a pause, outside the account's slots.
	// One warning per search, however many of its calls were limited.
	var warnOnce sync.Once
	get := func(path string, params url.Values) (gjson.Result, error) {
		data, err := fetch(path, params)
		var failure *gmailError
		if !errors.As(err, &failure) || !failure.rateLimited() {
			return data, err
		}
		wait := cmp.Or(failure.retryAfter, mailGmailBackoff)
		if wait > mailGmailMaxBackoff {
			return data, err
		}
		warnOnce.Do(func() {
			slog.Warn("Gmail rate limited, retrying", "account", s.account, "path", strings.SplitN(path, "/", 3)[1], "error", err.Error(), "wait", wait)
		})
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return data, err
		}
		return fetch(path, params)
	}
	return get
}

func (s *gmailSearcher) search(ctx context.Context, query mailQuery) ([]mailMessage, error) {
	token, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	get := s.getter(ctx, token)

	list, err := get("/messages", url.Values{"q": {query.raw}, "maxResults": {strconv.Itoa(query.limit)}})
	if err != nil {
		return nil, fmt.Errorf("listing messages: %w", err)
	}
	items := list.Get("messages").Array()
	messages := make([]mailMessage, len(items))
	failed := make([]error, len(items))
	// One thread read per thread, however many hits it holds
	threadIndex := map[string]int{}
	var threads []string
	for _, item := range items {
		if thread := item.Get("threadId").String(); thread != "" {
			if _, seen := threadIndex[thread]; !seen {
				threadIndex[thread] = len(threads)
				threads = append(threads, thread)
			}
		}
	}
	threadInfo := make([]gmailThread, len(threads))
	var wg sync.WaitGroup
	run := func(work func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			work()
		}()
	}
	for i, item := range items {
		id := item.Get("id").String()
		if cached, ok := mailGmailMessages.get(s.account, id); ok {
			messages[i] = cached
			continue
		}
		run(func() {
			data, err := get("/messages/"+url.PathEscape(id), url.Values{"format": {"full"}})
			if err != nil {
				failed[i] = fmt.Errorf("reading message: %w", err)
				return
			}
			messages[i] = gmailMessage(data)
			mailGmailMessages.put(s.account, id, messages[i], mailGmailMessageTTL)
		})
	}
	for i, thread := range threads {
		if cached, ok := mailGmailThreads.get(s.account, thread); ok {
			threadInfo[i] = cached
			continue
		}
		run(func() {
			// minimal carries each message's labels, oldest first, and no bodies
			if data, err := get("/threads/"+url.PathEscape(thread), url.Values{"format": {"minimal"}}); err == nil {
				threadInfo[i] = gmailThreadInfo(data)
				mailGmailThreads.put(s.account, thread, threadInfo[i], mailGmailThreadTTL)
			}
		})
	}
	wg.Wait()

	out := make([]mailMessage, 0, len(items))
	for i, message := range messages {
		if failed[i] == nil {
			if index, ok := threadIndex[message.ThreadID]; ok {
				message.DorRepliedLast = threadInfo[index].repliedLast
				message.DorLastSnippet, message.DorLastDate = threadInfo[index].lastSentSnippet, threadInfo[index].lastSentDate
				if unread, ok := threadInfo[index].unread[message.ID]; ok {
					message.Unread = unread
				}
			}
			out = append(out, message)
		}
	}
	if len(out) == 0 && len(items) > 0 {
		return nil, errors.Join(failed...)
	}
	return out, nil
}

func (s *gmailSearcher) message(ctx context.Context, id string) (mailMessage, error) {
	token, err := s.token(ctx)
	if err != nil {
		return mailMessage{}, err
	}
	get := s.getter(ctx, token)
	message, ok := mailGmailMessages.get(s.account, id)
	if !ok {
		data, err := get("/messages/"+url.PathEscape(id), url.Values{"format": {"full"}})
		var failure *gmailError
		// Gmail answers 400 "Invalid id value" for an id it could never have issued
		if errors.As(err, &failure) && (failure.status == http.StatusNotFound || failure.status == http.StatusBadRequest) {
			return mailMessage{}, errMailNotFound
		}
		if err != nil {
			return mailMessage{}, fmt.Errorf("reading message: %w", err)
		}
		message = gmailMessage(data)
		mailGmailMessages.put(s.account, id, message, mailGmailMessageTTL)
	}
	info, ok := mailGmailThreads.get(s.account, message.ThreadID)
	if !ok {
		if data, err := get("/threads/"+url.PathEscape(message.ThreadID), url.Values{"format": {"minimal"}}); err == nil {
			info = gmailThreadInfo(data)
			mailGmailThreads.put(s.account, message.ThreadID, info, mailGmailThreadTTL)
		}
	}
	message.DorRepliedLast = info.repliedLast
	message.DorLastSnippet, message.DorLastDate = info.lastSentSnippet, info.lastSentDate
	if unread, ok := info.unread[message.ID]; ok {
		message.Unread = unread
	}
	return message, nil
}

// What a minimal thread read tells about a search's hits, fresher than a cached message
type gmailThread struct {
	repliedLast *bool
	// When the account wrote last: the start of that message and when it went
	lastSentSnippet string
	lastSentDate    *time.Time
	unread          map[string]bool // message id -> unread
}

func gmailThreadInfo(thread gjson.Result) gmailThread {
	info := gmailThread{repliedLast: gmailSentLast(thread), unread: map[string]bool{}}
	messages := thread.Get("messages").Array()
	if info.repliedLast != nil && *info.repliedLast {
		for i := len(messages) - 1; i >= 0; i-- {
			if !slices.Contains(gmailLabels(messages[i]), "DRAFT") {
				info.lastSentSnippet = html.UnescapeString(messages[i].Get("snippet").String())
				if ms := messages[i].Get("internalDate").Int(); ms > 0 {
					date := time.UnixMilli(ms).UTC()
					info.lastSentDate = &date
				}
				break
			}
		}
	}
	for _, message := range messages {
		unread := false
		for _, label := range message.Get("labelIds").Array() {
			unread = unread || label.String() == "UNREAD"
		}
		info.unread[message.Get("id").String()] = unread
	}
	return info
}

func gmailLabels(message gjson.Result) []string {
	var labels []string
	for _, label := range message.Get("labelIds").Array() {
		labels = append(labels, label.String())
	}
	return labels
}

// Whether the newest message in a thread, drafts aside, is one the account sent
func gmailSentLast(thread gjson.Result) *bool {
	messages := thread.Get("messages").Array()
	for i := len(messages) - 1; i >= 0; i-- {
		labels := gmailLabels(messages[i])
		if !slices.Contains(labels, "DRAFT") {
			sent := slices.Contains(labels, "SENT")
			return &sent
		}
	}
	return nil
}

func gmailMessage(data gjson.Result) mailMessage {
	headers := map[string]string{}
	for _, header := range data.Get("payload.headers").Array() {
		name := strings.ToLower(header.Get("name").String())
		if _, ok := headers[name]; !ok {
			headers[name] = header.Get("value").String()
		}
	}
	unread := false
	for _, label := range data.Get("labelIds").Array() {
		unread = unread || label.String() == "UNREAD"
	}
	return mailMessage{
		ID: data.Get("id").String(), ThreadID: data.Get("threadId").String(),
		Date: time.UnixMilli(data.Get("internalDate").Int()).UTC(),
		From: headers["from"], To: headers["to"], Subject: headers["subject"], Unread: unread,
		Snippet:     html.UnescapeString(data.Get("snippet").String()),
		BodyText:    truncateRunes(gmailBodyText(data.Get("payload")), mailBodyCap),
		attachments: gmailAttachments(data.Get("payload")),
	}
}

// The first text/plain part of a Gmail payload, else the first text/html part as text
func gmailBodyText(payload gjson.Result) string {
	var plain, htmlText string
	var walk func(part gjson.Result)
	walk = func(part gjson.Result) {
		data := part.Get("body.data").String()
		if data != "" && part.Get("filename").String() == "" {
			body, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
			if err == nil {
				switch part.Get("mimeType").String() {
				case "text/plain":
					if plain == "" {
						plain = collapseSpace(string(body))
					}
				case "text/html":
					if htmlText == "" {
						htmlText = htmlToText(body)
					}
				}
			}
		}
		for _, child := range part.Get("parts").Array() {
			walk(child)
		}
	}
	walk(payload)
	return cmp.Or(plain, htmlText)
}
