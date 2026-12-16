package luna

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
