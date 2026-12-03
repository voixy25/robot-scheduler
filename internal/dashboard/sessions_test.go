package dashboard

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSession(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, sessionFileName), []byte("RSFRAME1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRecordingsListUploadsAndSessions(t *testing.T) {
	d := uploadDashboard(t)
	t.Cleanup(d.Close)
	extra := t.TempDir()
	if err := d.AddSessionDir(extra); err != nil {
		t.Fatal(err)
	}
	d.SetRunner(func(string) error { return nil }, "walk")
	os.WriteFile(filepath.Join(d.uploadDir, "clip.mp4"), []byte("x"), 0o600)
	writeSession(t, d.uploadDir, "walk")
	os.WriteFile(filepath.Join(extra, "loop.rsf"), []byte("RSFRAME1\n"), 0o600)
	os.WriteFile(filepath.Join(extra, "notes.txt"), []byte("x"), 0o600)
	os.Mkdir(filepath.Join(extra, "empty"), 0o700)
	os.Symlink(filepath.Join(d.uploadDir, "walk"), filepath.Join(extra, "linked"))

	var list []recordingPayload
	getData(t, d, "/api/v1/recordings", &list)
	got := map[string]recordingPayload{}
	for _, r := range list {
		got[r.Name] = r
	}
	if len(got) != 3 {
		t.Fatalf("recordings = %+v", list)
	}
	if r := got["clip.mp4"]; r.Source != originUpload || r.ID != "clip.mp4" || !r.Runnable {
		t.Errorf("upload = %+v", r)
	}
	if r := got["walk"]; r.Source != originRecord || r.ID != "session:0:walk" || !r.Current {
		t.Errorf("session folder = %+v", r)
	}
	if r := got["loop.rsf"]; r.Source != originRecord || r.ID != "session:1:loop.rsf" {
		t.Errorf("loose session = %+v", r)
	}
}

func TestRunStartsRecordedSession(t *testing.T) {
	d := uploadDashboard(t)
	t.Cleanup(d.Close)
	var started string
	d.SetRunner(func(path string) error { started = path; return nil }, "")
	session := writeSession(t, d.uploadDir, "walk")
	if w := postRun(d, "session:0:walk"); w.Code != http.StatusSeeOther || started != session {
		t.Fatalf("status %d started %q", w.Code, started)
	}
	for _, id := range []string{"session:0:../walk", "session:1:walk", "session:-1:walk", "session:0", "session:x:walk", "session:0:missing"} {
		if w := postRun(d, id); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", id, w.Code)
		}
	}
}

func TestRecordSessionInProgressIsListedNotRunnable(t *testing.T) {
	d := uploadDashboard(t)
	t.Cleanup(d.Close)
	d.SetRunner(func(string) error { return nil }, "")
	session := writeSession(t, d.uploadDir, "today")
	if err := d.SetRecordSession(session); err != nil {
		t.Fatal(err)
	}
	var list []recordingPayload
	getData(t, d, "/api/v1/recordings", &list)
	if len(list) != 1 || list[0].Runnable || list[0].Source != originRecord {
		t.Fatalf("recordings = %+v", list)
	}
	if w := postRun(d, "session:0:today"); w.Code != http.StatusBadRequest {
		t.Fatalf("running the session being written: %d", w.Code)
	}
}

func TestPageShowsSessionsWithoutRunner(t *testing.T) {
	d := uploadDashboard(t)
	t.Cleanup(d.Close)
	session := writeSession(t, d.uploadDir, "today")
	if err := d.SetRecordSession(session); err != nil {
		t.Fatal(err)
	}
	body := get(d, "/").Body.String()
	if !strings.Contains(body, "today") || strings.Contains(body, `action="/runs"`) {
		t.Fatalf("page must list the session without run buttons:\n%s", body)
	}
}
