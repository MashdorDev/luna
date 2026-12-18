package luna

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestServerHealthHandler(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	docker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/containers/json" || r.URL.Query().Get("all") != "true" {
			t.Errorf("unexpected docker call %s %s", r.Method, r.URL)
		}
		w.Write([]byte(`[{"Names":["/zeta"],"State":"exited","Status":"Exited (1) 2 hours ago"},{"Names":["/alpha"],"State":"running","Status":"Up 2 days (healthy)"}]`))
	}))
	docker.Listener = listener
	docker.Start()
	defer docker.Close()

	handler := newServerHealthHandler("secret", socket, []serverHealthMount{{Label: "tmp", Path: t.TempDir()}, {Label: "gone", Path: "/no/such/path"}})

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health/server", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: got %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/health/server", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	var got struct {
		Containers []serverHealthContainer
		Disks      []serverHealthDisk
		Errors     []string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Containers) != 2 || got.Containers[0].Name != "alpha" || got.Containers[1].State != "exited" {
		t.Errorf("containers: %+v", got.Containers)
	}
	if len(got.Disks) != 1 || got.Disks[0].Label != "tmp" || got.Disks[0].TotalGB <= 0 {
		t.Errorf("disks: %+v", got.Disks)
	}
	if len(got.Errors) != 1 {
		t.Errorf("errors: %v", got.Errors)
	}
}

func TestServerHealthDockerDown(t *testing.T) {
	handler := newServerHealthHandler("secret", filepath.Join(t.TempDir(), "none.sock"), nil)
	req := httptest.NewRequest(http.MethodGet, "/api/health/server", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
}
