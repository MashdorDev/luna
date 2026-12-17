package luna

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// Marks messages read or unread when Sol asks, by the ids search gave them. Gmail
// changes the UNREAD label in one call; Yahoo sets or clears \Seen over IMAP.

const mailReadMaxIDs = 100

// The account's key was granted before Luna asked for full Gmail access
var errMailReconnect = errors.New("this account's key cannot change mail: Dor must reconnect it in Luna")

type mailReadRequest struct {
	Account string   `json:"account"`
	IDs     []string `json:"ids"`
	// Absent means true
	Read *bool `json:"read"`
}

type mailReadResult struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// A mailbox whose messages can be marked read; one result per id, in order
type mailMarker interface {
	markRead(ctx context.Context, ids []string, read bool) []mailReadResult
}

// POST {account, ids, read} answers {results: [{id, ok, error}]}
func newMailReadHandler(token string, list mailSourceList) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		var req mailReadRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "body must be JSON", http.StatusBadRequest)
			return
		}
		if req.Account == "" || len(req.IDs) == 0 || slices.Contains(req.IDs, "") {
			http.Error(w, "account and ids are required", http.StatusBadRequest)
			return
		}
		if len(req.IDs) > mailReadMaxIDs {
			http.Error(w, fmt.Sprintf("at most %d ids", mailReadMaxIDs), http.StatusBadRequest)
			return
		}
		read := req.Read == nil || *req.Read

		var results []mailReadResult
		sources, skipped, err := list()
		index := slices.IndexFunc(sources, func(s mailSource) bool { return strings.EqualFold(s.account, req.Account) })
		switch {
		case index >= 0:
			source := sources[index]
			marker, ok := source.searcher.(mailMarker)
			if !ok {
				results = mailReadAll(req.IDs, errors.New("this mailbox cannot mark mail read"))
				break
			}
			ctx, cancel := context.WithTimeout(r.Context(), mailAccountTimeout)
			defer cancel()
			results = marker.markRead(ctx, req.IDs, read)
		case slices.ContainsFunc(skipped, func(s string) bool { return strings.EqualFold(s, req.Account) }):
			results = mailReadAll(req.IDs, errMailReconnect)
		case err != nil:
			slog.Error("Connected mail accounts could not be read", "error", err)
			http.Error(w, "connected accounts unreadable", http.StatusBadGateway)
			return
		default:
			http.Error(w, "no such mailbox", http.StatusNotFound)
			return
		}
		failed := 0
		for _, result := range results {
			if !result.OK {
				failed++
			}
		}
		slog.Info("Mail marked", "account", req.Account, "read", read, "ids", len(req.IDs), "failed", failed)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(struct {
			Results []mailReadResult `json:"results"`
		}{results})
	})
}

// The same outcome for every id
func mailReadAll(ids []string, err error) []mailReadResult {
	results := make([]mailReadResult, len(ids))
	for i, id := range ids {
		results[i] = mailReadResult{ID: id, OK: err == nil}
		if err != nil {
			results[i].Error = err.Error()
		}
	}
	return results
}

// One batchModify for all ids: Gmail applies it to all of them or none
func (s *gmailSearcher) markRead(ctx context.Context, ids []string, read bool) []mailReadResult {
	if !s.modify {
		return mailReadAll(ids, errMailReconnect)
	}
	token, err := s.token(ctx)
	if err != nil {
		slog.Error("Mail mark failed", "account", s.account, "error", err)
		return mailReadAll(ids, errors.New("google sign-in failed"))
	}
	err = gmailBatchModify(ctx, token, ids, read)
	var failure *gmailError
	switch {
	case err == nil:
		// Search and message take unread from the thread cache; drop it so they see the change.
		// A cached message is the fallback when the thread re-read fails, so it changes too.
		mailGmailThreads.dropAccount(s.account)
		for _, id := range ids {
			mailGmailMessages.update(s.account, id, func(m *mailMessage) { m.Unread = !read })
		}
	case errors.As(err, &failure) && failure.status == http.StatusForbidden &&
		(failure.reason == "insufficientPermissions" || failure.reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT"):
		err = errMailReconnect
	case errors.As(err, &failure):
		// Google's own reason, such as an id it never issued; no secret in it
		err = fmt.Errorf("gmail refused: %w", err)
	default:
		slog.Error("Mail mark failed", "account", s.account, "error", err)
		err = errors.New("mark read failed")
	}
	return mailReadAll(ids, err)
}

func gmailBatchModify(ctx context.Context, token string, ids []string, read bool) error {
	change := map[string]any{"ids": ids}
	if read {
		change["removeLabelIds"] = []string{"UNREAD"}
	} else {
		change["addLabelIds"] = []string{"UNREAD"}
	}
	payload, _ := json.Marshal(change)
	request, err := http.NewRequestWithContext(ctx, "POST", mailGmailAPI+"/messages/batchModify", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := cockpitHTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	// Success is 204 with no body
	if response.StatusCode/100 != 2 {
		return gmailErrorFrom(response, body)
	}
	return nil
}

// Sets or clears \Seen with UID STORE, one folder at a time
func (s *imapMailSearcher) markRead(ctx context.Context, ids []string, read bool) []mailReadResult {
	results := make([]mailReadResult, len(ids))
	var folders []string
	byFolder := map[string][]int{}
	uids := map[string][]imap.UID{}
	for i, id := range ids {
		results[i].ID = id
		folder, uid, ok := parseIMAPMailID(id)
		if !ok {
			results[i].Error = errMailNotFound.Error()
			continue
		}
		if _, seen := byFolder[folder]; !seen {
			folders = append(folders, folder)
		}
		byFolder[folder] = append(byFolder[folder], i)
		uids[folder] = append(uids[folder], imap.UID(uid))
	}
	if len(folders) == 0 {
		return results
	}
	fail := func(indexes []int, reason string) {
		for _, i := range indexes {
			results[i].Error = reason
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	client, done, err := s.login(ctx)
	if err != nil {
		slog.Error("Mail mark failed", "account", s.user, "error", err)
		for _, folder := range folders {
			fail(byFolder[folder], "mail login failed")
		}
		return results
	}
	defer done()
	defer func() { client.Logout().Wait() }()

	op := imap.StoreFlagsAdd
	if !read {
		op = imap.StoreFlagsDel
	}
	for _, folder := range folders {
		indexes := byFolder[folder]
		if _, err := client.Select(folder, nil).Wait(); err != nil {
			slog.Error("Mail mark failed", "account", s.user, "folder", folder, "error", err)
			fail(indexes, "folder could not be opened")
			continue
		}
		// UID STORE passes over a uid the folder no longer has, so find which still exist
		set := imap.UIDSetNum(uids[folder]...)
		found, err := client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
		if err == nil {
			store := &imap.StoreFlags{Op: op, Silent: true, Flags: []imap.Flag{imap.FlagSeen}}
			err = client.Store(set, store, nil).Close()
		}
		if err != nil {
			slog.Error("Mail mark failed", "account", s.user, "folder", folder, "error", err)
			fail(indexes, "mark read failed")
			continue
		}
		exists := found.AllUIDs()
		for _, i := range indexes {
			if _, uid, _ := parseIMAPMailID(ids[i]); slices.Contains(exists, imap.UID(uid)) {
				results[i].OK = true
			} else {
				results[i].Error = errMailNotFound.Error()
			}
		}
	}
	return results
}

// Splits a folder:uid id; a folder name may hold a colon, so the uid follows the last one
func parseIMAPMailID(id string) (folder string, uid uint32, ok bool) {
	at := strings.LastIndex(id, ":")
	n, err := strconv.ParseUint(id[at+1:], 10, 32)
	if at < 1 || err != nil || n == 0 {
		return "", 0, false
	}
	return id[:at], uint32(n), true
}
