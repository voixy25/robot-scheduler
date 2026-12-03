package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Runner starts a scheduler run on the recording at path, replacing any run in progress.
type Runner func(path string) error

type recording struct {
	Name     string
	SizeMB   float64
	Uploaded time.Time
	Current  bool
}

// SetRunner lets the dashboard list stored recordings and start runs on them.
// label names the recording this dashboard is showing ("" while idle). Call before serving.
func (d *Dashboard) SetRunner(run Runner, label string) {
	d.runner, d.runLabel = run, label
}

func (d *Dashboard) recordings() []recording {
	if d.uploadDir == "" {
		return nil
	}
	entries, err := os.ReadDir(d.uploadDir)
	if err != nil {
		return nil
	}
	var list []recording
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if !validRecordingName(e.Name()) {
			continue
		}
		list = append(list, recording{Name: e.Name(), SizeMB: float64(info.Size()) / (1 << 20),
			Uploaded: info.ModTime(), Current: e.Name() == d.runLabel})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Uploaded.After(list[j].Uploaded) })
	return list
}

var errUnknownRecording = errors.New("Unknown recording.")

// validRecordingName accepts a plain, visible file name with a video extension.
// Separators of either OS, NUL bytes and dot files are rejected, so a name can
// never address anything outside the upload folder.
func validRecordingName(name string) bool {
	if name == "" || name[0] == '.' || strings.ContainsAny(name, "/\\\x00") ||
		filepath.Base(name) != name || !filepath.IsLocal(name) {
		return false
	}
	_, ok := videoExtensionSet[strings.ToLower(filepath.Ext(name))]
	return ok
}

// resolveRecording maps a submitted name to a stored file, rejecting any path component.
func (d *Dashboard) resolveRecording(name string) (string, error) {
	if !validRecordingName(name) {
		return "", errUnknownRecording
	}
	path := filepath.Join(d.uploadDir, name)
	// Lstat, not Stat: a symlink planted in the folder must not lead the run outside it.
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errUnknownRecording
	}
	return path, nil
}

func (d *Dashboard) startRun(w http.ResponseWriter, r *http.Request) {
	if d.runner == nil || d.uploadDir == "" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || !sameOrigin(r) {
		http.Error(w, "Same-origin request required", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	path, err := d.resolveRecording(r.PostForm.Get("file"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := d.runner(path); err != nil {
		http.Error(w, fmt.Sprintf("Could not start run: %v", err), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
