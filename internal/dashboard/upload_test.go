package dashboard

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/voixy25/robot-scheduler/internal/engine"
)

func uploadDashboard(t *testing.T) *Dashboard {
	t.Helper()
	d := New(func() engine.Stats { return engine.Stats{} }, func() engine.Settings { return engine.Settings{BatchSize: 1} },
		func(engine.Settings) error { return nil })
	if err := d.EnableUploads(t.TempDir(), "robot-scheduler"); err != nil {
		t.Fatal(err)
	}
	return d
}

func videoRequest(t *testing.T, host, contentType string, body []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="video"; filename="clip.mp4"`)
	h.Set("Content-Type", contentType)
	part, _ := w.CreatePart(h)
	part.Write(body)
	w.Close()
	req := httptest.NewRequest(http.MethodPost, "http://"+host+"/uploads", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func TestUploadStoresVideoAndReturnsCommand(t *testing.T) {
	d := uploadDashboard(t)
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, videoRequest(t, "127.0.0.1:8080", "video/mp4", []byte("fake-mp4")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var res uploadResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(d.uploadDir, res.File))
	if err != nil || string(data) != "fake-mp4" || !strings.HasSuffix(res.File, ".mp4") {
		t.Fatalf("stored %q %q %v", res.File, data, err)
	}
	if !strings.Contains(res.Command, "--camera 'file:") {
		t.Errorf("command %q", res.Command)
	}
}

func TestUploadRejectsNonVideo(t *testing.T) {
	rec := httptest.NewRecorder()
	uploadDashboard(t).ServeHTTP(rec, videoRequest(t, "127.0.0.1", "text/html", []byte("<p>")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestLANHostRequiresOptIn(t *testing.T) {
	d := uploadDashboard(t)
	get := func(host string) int {
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://"+host+"/record", nil))
		return rec.Code
	}
	if code := get("192.168.1.20:8080"); code != http.StatusForbidden {
		t.Fatalf("LAN before opt-in: %d", code)
	}
	d.AllowLAN()
	if code := get("192.168.1.20:8080"); code != http.StatusOK {
		t.Fatalf("LAN after opt-in: %d", code)
	}
	if code := get("evil.example:8080"); code != http.StatusForbidden {
		t.Fatalf("hostname accepted: %d", code)
	}
}

func TestUploadRejectsWhenFolderFull(t *testing.T) {
	d := uploadDashboard(t)
	big, err := os.Create(filepath.Join(d.uploadDir, "old.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	// Sparse file: one byte at the cap uses no real disk space.
	big.WriteAt([]byte{0}, MaxUploadDirBytes-1)
	big.Close()
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, videoRequest(t, "127.0.0.1", "video/mp4", []byte("x")))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestChunkedUploadUsesRemainingQuota(t *testing.T) {
	for _, tc := range []struct {
		name        string
		quotaOffset int64
		status      int
	}{
		{"fits", 0, http.StatusOK},
		{"over quota", -128, http.StatusInsufficientStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := uploadDashboard(t)
			req := videoRequest(t, "127.0.0.1", "video/mp4", make([]byte, 128))
			remaining := req.ContentLength + tc.quotaOffset
			req.ContentLength = -1
			old := filepath.Join(d.uploadDir, "old.mp4")
			if err := os.WriteFile(old, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(old, MaxUploadDirBytes-remaining); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			d.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			if tc.status != http.StatusOK {
				used, err := dirSize(d.uploadDir)
				if err != nil || used != MaxUploadDirBytes-remaining {
					t.Fatalf("rejected upload left data behind: used %d, err %v", used, err)
				}
			}
		})
	}
}

func TestUploadRejectsConcurrent(t *testing.T) {
	d := uploadDashboard(t)
	d.uploadMu.Lock()
	defer d.uploadMu.Unlock()
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, videoRequest(t, "127.0.0.1", "video/mp4", []byte("x")))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d", rec.Code)
	}
	other := uploadDashboard(t)
	rec = httptest.NewRecorder()
	other.ServeHTTP(rec, videoRequest(t, "127.0.0.1", "video/mp4", []byte("x")))
	if rec.Code != http.StatusOK {
		t.Fatalf("independent dashboard status %d: %s", rec.Code, rec.Body)
	}
}

func TestUploadReleasesLockWhenQuotaCheckFails(t *testing.T) {
	d := uploadDashboard(t)
	if err := os.Remove(d.uploadDir); err != nil {
		t.Fatal(err)
	}
	send := func(want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, videoRequest(t, "127.0.0.1", "video/mp4", []byte("video")))
		if rec.Code != want {
			t.Fatalf("status %d, want %d: %s", rec.Code, want, rec.Body)
		}
	}
	send(http.StatusInternalServerError)
	if err := os.Mkdir(d.uploadDir, 0o750); err != nil {
		t.Fatal(err)
	}
	send(http.StatusOK)
}
