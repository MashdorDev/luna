package luna

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCustomAPIRequestAcceptLanguage(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Accept-Language")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{"default when unset", map[string]string{"User-Agent": "glance-earnings-calendar"}, defaultAcceptLanguage},
		{"config value kept", map[string]string{"accept-language": "fr-CA"}, "fr-CA"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := &CustomAPIRequest{URL: srv.URL, Headers: c.headers}
			if err := req.initialize(); err != nil {
				t.Fatal(err)
			}
			if _, err := fetchCustomAPIResponse(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("Accept-Language = %q, want %q", got, c.want)
			}
		})
	}
}
