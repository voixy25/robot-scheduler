package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func postRun(d *Dashboard, file string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/runs", strings.NewReader(url.Values{"file": {file}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, req)
	return rec
}

func TestRunStartsStoredRecording(t *testing.T) {
	d := uploadDashboard(t)
	var started string
	d.SetRunner(func(path string) error { started = path; return nil }, "")
	os.WriteFile(filepath.Join(d.uploadDir, "clip.mp4"), []byte("x"), 0o600)
	rec := postRun(d, "clip.mp4")
	if rec.Code != http.StatusSeeOther || started != filepath.Join(d.uploadDir, "clip.mp4") {
		t.Fatalf("status %d started %q", rec.Code, started)
	}
	page := httptest.NewRecorder()
	d.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil))
	if !strings.Contains(page.Body.String(), "clip.mp4") {
		t.Error("recording missing from dashboard list")
	}
}

func TestRunRejectsPathsOutsideUploads(t *testing.T) {
	d := uploadDashboard(t)
	d.SetRunner(func(string) error { t.Fatal("runner called"); return nil }, "")
	for _, name := range []string{"../main.go", "/etc/passwd", "", ".hidden", "missing.mp4"} {
		if rec := postRun(d, name); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d", name, rec.Code)
		}
	}
}
