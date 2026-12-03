package dashboard

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"testing"
)

// fillUploadDir leaves free bytes of quota in the upload folder using a sparse file.
func fillUploadDir(t *testing.T, d *Dashboard, free int64) {
	t.Helper()
	big, err := os.Create(filepath.Join(d.uploadDir, "old.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	defer big.Close()
	if err := big.Truncate(MaxUploadDirBytes - free); err != nil {
		t.Fatal(err)
	}
}

func uploadEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestUploadOfUnknownLengthCannotExceedFolderQuota(t *testing.T) {
	d := uploadDashboard(t)
	fillUploadDir(t, d, 16)
	req := videoRequest(t, "127.0.0.1", "video/mp4", bytes.Repeat([]byte("x"), 4096))
	req.ContentLength = -1 // chunked upload: the size is unknown up front
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if names := uploadEntries(t, d.uploadDir); len(names) != 1 {
		t.Fatalf("partial upload left behind: %v", names)
	}
}

func TestUploadIgnoresClientFilename(t *testing.T) {
	d := uploadDashboard(t)
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="video"; filename="../../escape.mp4"`)
	h.Set("Content-Type", "video/mp4")
	part, err := w.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("clip")); err != nil {
		t.Fatal(err)
	}
	w.Close()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/uploads", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(d.uploadDir, "..", "..", "escape.mp4")); !os.IsNotExist(err) {
		t.Fatalf("client filename escaped the upload folder: %v", err)
	}
	if names := uploadEntries(t, d.uploadDir); len(names) != 1 || names[0] == "escape.mp4" {
		t.Fatalf("stored %v", names)
	}
}

func TestRunRejectsSymlinksAndNonVideoFiles(t *testing.T) {
	d := uploadDashboard(t)
	d.SetRunner(func(path string) error { t.Fatalf("runner called with %s", path); return nil }, "")
	outside := filepath.Join(t.TempDir(), "secret.mp4")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(d.uploadDir, "link.mp4")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.uploadDir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link.mp4", "notes.txt", "sub/clip.mp4", `..\clip.mp4`, "clip.mp4\x00.txt"} {
		if rec := postRun(d, name); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d", name, rec.Code)
		}
	}
}

func TestRecordingListSkipsSymlinks(t *testing.T) {
	d := uploadDashboard(t)
	outside := filepath.Join(t.TempDir(), "secret.mp4")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(d.uploadDir, "link.mp4")); err != nil {
		t.Fatal(err)
	}
	if list := d.recordings(); len(list) != 0 {
		t.Fatalf("symlink listed: %+v", list)
	}
}
