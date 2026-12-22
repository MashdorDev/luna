package luna

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func solServer(t *testing.T, body string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Status-Token") != "tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func solWidget(url string) *cockpitWidget {
	widget := &cockpitWidget{}
	widget.Sol.URL = url
	widget.Sol.Token = "tok"
	return widget
}

func TestCockpitSolWaitingIsAmber(t *testing.T) {
	server := solServer(t, `{"n8n":"up","lastDigest":{"at":"2026-12-22T14:30:00Z","emails":24,"waiting":3},
		"digests":[{"label":"Tue 22 Dec 07:30","emails":24,"waiting":3},{"label":"Mon 21 Dec 20:30","emails":3,"waiting":0}]}`)
	rows, err := solWidget(server.URL).fetchSol(time.Date(2026, 12, 22, 16, 45, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows", len(rows))
	}
	row := rows[0]
	if row.Tone != "warn" || row.Big != "3" || row.Label != "emails waiting in Sol" || row.Sub != "24 emails read in the digest 2h ago" {
		t.Fatalf("got tone %q big %q label %q sub %q", row.Tone, row.Big, row.Label, row.Sub)
	}
	if len(row.Items) != 2 || row.Items[0].Tag != "3 of 24 waiting" || row.Items[0].Tone != "warn" || row.Items[1].Tone != "" || row.Items[0].URL != "/infra" {
		t.Fatalf("got items %+v", row.Items)
	}
}

func TestCockpitSolEmptyDigestCanWait(t *testing.T) {
	server := solServer(t, `{"n8n":"up","lastDigest":{"at":"2026-12-19T14:30:00Z","emails":1,"waiting":0},"digests":[]}`)
	rows, err := solWidget(server.URL).fetchSol(time.Date(2026, 12, 22, 16, 45, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Tone != "" || rows[0].Sub != "1 email read in the digest 3d ago" {
		t.Fatalf("got %+v", rows)
	}
}

func TestCockpitSolOverdueIsRed(t *testing.T) {
	server := solServer(t, `{"n8n":"up","overdue":true,"last_run_ok":false,"dueSlot":"2026-12-22T16:00:00.000-07:00",
		"lastDigest":{"at":"2026-12-22T15:00:00Z","emails":5,"waiting":0},"digests":[]}`)
	rows, err := solWidget(server.URL).fetchSol(time.Date(2026, 12, 23, 0, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Tone != "hot" || rows[0].Sub != "The 16:00 digest did not run, last one 9h ago" {
		t.Fatalf("got %+v", rows)
	}
}

func TestCockpitSolOverdueWithNoDigestIsRed(t *testing.T) {
	server := solServer(t, `{"n8n":"up","overdue":true,"dueSlot":"2026-12-22T08:00:00.000-07:00","lastDigest":null,"digests":[]}`)
	rows, err := solWidget(server.URL).fetchSol(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Tone != "hot" || rows[0].Sub != "The 08:00 digest did not run" {
		t.Fatalf("got %+v", rows)
	}
}

func TestCockpitSolDownFails(t *testing.T) {
	server := solServer(t, `{"n8n":"down"}`)
	if _, err := solWidget(server.URL).fetchSol(time.Now()); err == nil {
		t.Fatal("want an error when n8n is down")
	}
	bad := solWidget(server.URL)
	bad.Sol.Token = "wrong"
	if _, err := bad.fetchSol(time.Now()); err == nil {
		t.Fatal("want an error on a bad token")
	}
}
