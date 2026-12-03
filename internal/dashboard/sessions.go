package dashboard

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// sessionFileName matches the file --record writes inside a session folder
	// (internal/source sessionName).
	sessionFileName = "session.rsf"
	sessionExt      = ".rsf"
	// sessionIDPrefix marks POST /runs values that name a --record session as
	// "session:<folder index>:<entry>". Upload names must carry a video
	// extension and no separators, so the two never collide.
	sessionIDPrefix = "session:"
)

// AddSessionDir lists --record sessions found in dir: session folders holding
// session.rsf, and loose .rsf files. The upload folder is always scanned too.
// Call before serving.
func (d *Dashboard) AddSessionDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("session folder %q: %w", dir, err)
	}
	for _, known := range d.sessionDirs {
		if known == abs {
			return nil
		}
	}
	d.sessionDirs = append(d.sessionDirs, abs)
	return nil
}

// SetRecordSession lists the session this run is writing with --record.
// It is shown as a recording but cannot be started while it is being written.
// Call before serving.
func (d *Dashboard) SetRecordSession(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("record session %q: %w", path, err)
	}
	d.recordSession = abs
	return nil
}

// sessionFolders returns the scanned folders: uploads first, then AddSessionDir order.
func (d *Dashboard) sessionFolders() []string {
	dirs := make([]string, 0, len(d.sessionDirs)+1)
	if d.uploadDir != "" {
		dirs = append(dirs, d.uploadDir)
	}
	for _, dir := range d.sessionDirs {
		if dir != d.uploadDir {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func (d *Dashboard) recordedSessions() []recording {
	var list []recording
	seen := map[string]bool{}
	for i, dir := range d.sessionFolders() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			info, ok := sessionInfo(path)
			if !ok {
				continue
			}
			id := sessionIDPrefix + strconv.Itoa(i) + ":" + e.Name()
			list = append(list, newRecording(id, e.Name(), originRecord, path, info, d.runLabel))
			seen[path] = true
		}
	}
	if d.recordSession != "" && !seen[d.recordSession] {
		if info, ok := sessionInfo(d.recordSession); ok {
			rec := newRecording("", filepath.Base(d.recordSession), originRecord, d.recordSession, info, d.runLabel)
			rec.Current = true
			list = append(list, rec)
		}
	}
	return list
}

// sessionInfo describes the session at path: a regular .rsf file, or a real
// folder (not a symlink) holding a regular session.rsf. Symlinks are refused
// at both levels so a planted link cannot lead a replay outside the folder.
func sessionInfo(path string) (os.FileInfo, bool) {
	name := filepath.Base(path)
	if !plainName(name) {
		return nil, false
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false
	}
	if info.Mode().IsRegular() {
		return info, strings.EqualFold(filepath.Ext(name), sessionExt)
	}
	if !info.IsDir() {
		return nil, false
	}
	inner, err := os.Lstat(filepath.Join(path, sessionFileName))
	if err != nil || !inner.Mode().IsRegular() {
		return nil, false
	}
	return inner, true
}

// resolveSession maps "session:<index>:<entry>" to a session path.
func (d *Dashboard) resolveSession(id string) (string, error) {
	index, name, ok := strings.Cut(strings.TrimPrefix(id, sessionIDPrefix), ":")
	if !ok {
		return "", errUnknownRecording
	}
	i, err := strconv.Atoi(index)
	dirs := d.sessionFolders()
	if err != nil || i < 0 || i >= len(dirs) || !plainName(name) {
		return "", errUnknownRecording
	}
	path := filepath.Join(dirs[i], name)
	if _, ok := sessionInfo(path); !ok || path == d.recordSession {
		return "", errUnknownRecording
	}
	return path, nil
}
