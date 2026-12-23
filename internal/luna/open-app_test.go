package luna

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleOpenSpark(t *testing.T) {
	rec := httptest.NewRecorder()
	handleOpenSpark(rec, httptest.NewRequest("GET", "/open/spark", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content type %q", ct)
	}
	if n := strings.Count(rec.Body.String(), `"readdle-spark://"`); n != 2 {
		t.Fatalf("want the link and the script to point at Spark, got %d", n)
	}
}
