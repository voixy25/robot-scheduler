package dashboard

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MaxUploadBytes caps one phone recording (about 5 minutes of 1080p H.264).
const MaxUploadBytes = 512 << 20

// MaxUploadDirBytes caps all stored recordings so LAN clients cannot fill the disk.
const MaxUploadDirBytes = 4 << 30

// uploadDeadline bounds one upload, so a slow-drip body cannot hold a connection forever.
const uploadDeadline = 10 * time.Minute

const folderFullMessage = "Upload folder is full (4 GB). Delete old recordings first."

func dirSize(dir string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("read upload folder: %w", err)
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total, nil
}

var videoExtensions = map[string]string{
	"video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm",
	"video/3gpp": ".3gp", "video/x-matroska": ".mkv",
}

var videoExtensionSet = func() map[string]struct{} {
	set := map[string]struct{}{}
	for _, ext := range videoExtensions {
		set[ext] = struct{}{}
	}
	return set
}()

// AllowLAN accepts requests addressed to any IP literal, so phones on the
// local network can open the dashboard. Hostnames other than localhost stay
// rejected, which keeps DNS-rebinding protection. Call before serving.
func (d *Dashboard) AllowLAN() { d.allowLAN = true }

// EnableUploads stores phone recordings in dir and prints how to schedule
// them for YOLO inference with binary. Call before serving.
func (d *Dashboard) EnableUploads(dir, binary string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return fmt.Errorf("create upload folder: %w", err)
	}
	d.uploadDir, d.binary = abs, binary
	return nil
}

func (d *Dashboard) hostAllowed(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || d.allowLAN)
}

func (d *Dashboard) recordPage(w http.ResponseWriter, r *http.Request) {
	render(w, "record.html", struct{ UploadsEnabled bool }{d.uploadDir != ""})
}

type uploadResult struct {
	File    string `json:"file"`
	Bytes   int64  `json:"bytes"`
	Command string `json:"command"`
	// Runnable is true when this dashboard can start the run itself via POST /runs.
	Runnable bool `json:"runnable"`
}

func (d *Dashboard) upload(w http.ResponseWriter, r *http.Request) {
	if d.uploadDir == "" {
		http.Error(w, "Uploads disabled. Start with --uploads DIR.", http.StatusNotFound)
		return
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || !sameOrigin(r) {
		http.Error(w, "Same-origin request required", http.StatusForbidden)
		return
	}
	if !d.uploadMu.TryLock() {
		http.Error(w, "Another upload is in progress. Try again shortly.", http.StatusTooManyRequests)
		return
	}
	defer d.uploadMu.Unlock()
	if r.ContentLength > MaxUploadBytes {
		http.Error(w, "Video exceeds the 512 MB limit.", http.StatusRequestEntityTooLarge)
		return
	}
	used, err := dirSize(d.uploadDir)
	if err != nil {
		http.Error(w, "Could not check the upload folder.", http.StatusInternalServerError)
		return
	}
	// Chunked uploads report ContentLength -1, so the body itself is capped at
	// whichever is smaller: the per-file limit or the folder's remaining quota.
	remaining := MaxUploadDirBytes - used
	if remaining <= 0 || r.ContentLength > remaining {
		http.Error(w, folderFullMessage, http.StatusInsufficientStorage)
		return
	}
	limit := min(MaxUploadBytes, remaining)
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadDeadline))
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	part, err := videoPart(r)
	if err != nil {
		if !writeSizeError(w, err, limit) {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}
	defer part.Close()
	ext := videoExtensions[mediaType(part.Header.Get("Content-Type"))]
	path, size, err := d.save(part, ext)
	if err != nil {
		if !writeSizeError(w, err, limit) {
			http.Error(w, "Could not store the video.", http.StatusInternalServerError)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(uploadResult{File: filepath.Base(path), Bytes: size,
		Command:  fmt.Sprintf("%s --source live --camera 'file:%s' --web 127.0.0.1:8080", d.binary, path),
		Runnable: d.runner != nil})
}

// writeSizeError answers a body that hit the byte limit and reports whether it did.
// A limit below MaxUploadBytes came from the folder quota, so that case is 507.
func writeSizeError(w http.ResponseWriter, err error, limit int64) bool {
	var tooLarge *http.MaxBytesError
	switch {
	case !errors.As(err, &tooLarge):
		return false
	case limit < MaxUploadBytes:
		http.Error(w, folderFullMessage, http.StatusInsufficientStorage)
	default:
		http.Error(w, "Video exceeds the 512 MB limit.", http.StatusRequestEntityTooLarge)
	}
	return true
}

func videoPart(r *http.Request) (*multipart.Part, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, errors.New("Send the video as multipart/form-data.")
	}
	for {
		part, err := reader.NextPart()
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, err
		}
		if err != nil {
			return nil, errors.New("Missing \"video\" file field.")
		}
		if part.FormName() != "video" {
			part.Close()
			continue
		}
		if _, ok := videoExtensions[mediaType(part.Header.Get("Content-Type"))]; !ok {
			part.Close()
			return nil, errors.New("Unsupported video type. Use MP4, MOV, WebM, 3GP or MKV.")
		}
		return part, nil
	}
}

func mediaType(contentType string) string {
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return strings.ToLower(media)
}

func (d *Dashboard) save(src io.Reader, ext string) (string, int64, error) {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", 0, err
	}
	name := fmt.Sprintf("phone-%s-%s%s", time.Now().Format("20060102-150405"), hex.EncodeToString(random), ext)
	path := filepath.Join(d.uploadDir, name)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return "", 0, err
	}
	size, err := io.Copy(file, src)
	if err = errors.Join(err, file.Close()); err != nil {
		os.Remove(path)
		return "", 0, err
	}
	return path, size, nil
}
