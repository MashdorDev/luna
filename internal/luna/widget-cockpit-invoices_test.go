package luna

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCockpitMoney(t *testing.T) {
	cases := map[string]string{
		cockpitMoney("USD", 3275):  "$3,275",
		cockpitMoney("USD", 182.6): "$183",
		cockpitMoney("CAD", 40):    "CA$40",
		cockpitMoney("MXN", 1200):  "MXN 1,200",
		cockpitMoney("USD", -50):   "-$50",
		cockpitMoney("USD", -0.2):  "$0",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestCockpitInvoicesReadAsMoney(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/companies/current":
			w.Write([]byte(`{"data":{"settings":{"name":"Studio","currency_id":"2"}}}`))
		case "/api/v1/statics":
			w.Write([]byte(`{"currencies":[{"id":"1","code":"USD"},{"id":"2","code":"CAD"}]}`))
		case "/api/v1/invoices":
			client := `"client":{"display_name":"Acme","settings":{"currency_id":"1"}}`
			if r.URL.Query().Get("client_status") == "draft" {
				w.Write([]byte(`{"data":[{"id":"d1","number":"9","amount":182.6,` + client + `}]}`))
				return
			}
			w.Write([]byte(`{"data":[{"id":"a1","number":"7","balance":3275,"due_date":"2026-11-01",` + client + `}],"meta":{"pagination":{"total":1}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	widget := &cockpitWidget{lookups: cockpitLookups{companies: map[int]cockpitCompany{}}}
	widget.Invoices = make([]struct {
		URL   string `yaml:"url"`
		Token string `yaml:"token"`
	}, 1)
	widget.Invoices[0].URL = server.URL
	rows, err := widget.fetchInvoices(0, time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	late, draft := rows[0], rows[1]
	if late.Big != "$3,275" || late.Label != "overdue, Acme" || late.Items[0].Tag != "$3,275" {
		t.Errorf("late row reads %q %q %q", late.Big, late.Label, late.Items[0].Tag)
	}
	if draft.Big != "$183" || draft.Label != "in draft" || draft.Items[0].Tag != "$183" {
		t.Errorf("draft row reads %q %q %q", draft.Big, draft.Label, draft.Items[0].Tag)
	}
}
