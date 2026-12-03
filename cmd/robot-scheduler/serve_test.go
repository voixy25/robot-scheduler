package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/voixy25/robot-scheduler/internal/dashboard"
)

func TestHubKeepsUploadsOnOneDashboard(t *testing.T) {
	h := &hub{o: options{uploads: t.TempDir()}}
	uploadPanel, err := h.idle()
	if err != nil {
		t.Fatal(err)
	}
	h.uploadPanel = uploadPanel
	h.current = dashboard.New(nil, nil, nil)
	uploadPanel.Close()

	body := strings.NewReader("--recording\r\n" +
		"Content-Disposition: form-data; name=\"video\"; filename=\"test.mp4\"\r\n" +
		"Content-Type: video/mp4\r\n\r\nvideo\r\n--recording--\r\n")
	r := httptest.NewRequest(http.MethodPost, "http://localhost/uploads", body)
	r.Header.Set("Content-Type", "multipart/form-data; boundary=recording")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"runnable":true`) {
		t.Fatalf("upload returned %d: %s", w.Code, w.Body)
	}
}
