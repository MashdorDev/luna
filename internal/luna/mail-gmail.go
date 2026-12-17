package luna

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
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

// Parallel message and thread reads per account, kept under Gmail's per-user rate limit
const mailGmailParallel = 8

// One Google account searched through the Gmail API with the full Gmail query
type gmailSearcher struct {
	token func(ctx context.Context) (string, error)
}

// mailSources lists the connected Google accounts with mail access, and those without it
func (connect *calendarConnect) mailSources() (sources []mailSource, skipped []string, err error) {
	store, err := connect.load()
	if err != nil {
		return nil, nil, err
	}
	var order []string
	hasMail := map[string]bool{}
	for _, account := range store.Accounts {
		if _, ok := connect.app(account.ClientID); !ok {
			continue
		}
		key := strings.ToLower(account.Email)
		if _, seen := hasMail[key]; !seen {
			order = append(order, account.Email)
		}
		hasMail[key] = hasMail[key] || account.hasMail()
	}
	for _, email := range order {
		if !hasMail[strings.ToLower(email)] {
			skipped = append(skipped, email)
			continue
		}
		sources = append(sources, mailSource{account: email, searcher: &gmailSearcher{token: func(ctx context.Context) (string, error) {
			token, _, err := connect.accessToken(ctx, email)
			return token, err
		}}})
	}
	return sources, skipped, nil
}

func (s *gmailSearcher) search(ctx context.Context, query mailQuery) ([]mailMessage, error) {
	token, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	get := func(path string, params url.Values) (gjson.Result, error) {
		request, err := http.NewRequestWithContext(ctx, "GET", mailGmailAPI+path+"?"+params.Encode(), nil)
		if err != nil {
			return gjson.Result{}, err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		return cockpitFetch(request)
	}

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
	repliedLast := make([]*bool, len(threads))
	var wg sync.WaitGroup
	slots := make(chan struct{}, mailGmailParallel)
	run := func(work func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			work()
		}()
	}
	for i, item := range items {
		run(func() {
			data, err := get("/messages/"+url.PathEscape(item.Get("id").String()), url.Values{"format": {"full"}})
			if err != nil {
				failed[i] = fmt.Errorf("reading message: %w", err)
				return
			}
			messages[i] = gmailMessage(data)
		})
	}
	for i, thread := range threads {
		run(func() {
			// minimal carries each message's labels, oldest first, and no bodies
			if data, err := get("/threads/"+url.PathEscape(thread), url.Values{"format": {"minimal"}}); err == nil {
				repliedLast[i] = gmailSentLast(data)
			}
		})
	}
	wg.Wait()

	out := make([]mailMessage, 0, len(items))
	for i, message := range messages {
		if failed[i] == nil {
			if index, ok := threadIndex[message.ThreadID]; ok {
				message.DorRepliedLast = repliedLast[index]
			}
			out = append(out, message)
		}
	}
	if len(out) == 0 && len(items) > 0 {
		return nil, errors.Join(failed...)
	}
	return out, nil
}

// Whether the newest message in a thread, drafts aside, is one the account sent
func gmailSentLast(thread gjson.Result) *bool {
	messages := thread.Get("messages").Array()
	for i := len(messages) - 1; i >= 0; i-- {
		var labels []string
		for _, label := range messages[i].Get("labelIds").Array() {
			labels = append(labels, label.String())
		}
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
		Snippet:  html.UnescapeString(data.Get("snippet").String()),
		BodyText: truncateRunes(gmailBodyText(data.Get("payload")), mailBodyCap),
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
