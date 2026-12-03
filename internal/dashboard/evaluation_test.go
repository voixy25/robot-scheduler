package dashboard

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testCSV = "time_seconds,fifo_iou,adaptive_iou\n0.5,0.4,0.8\n1.0,0.6,NaN\nbad,1,1\n1.5,0.2,0.6\n"

func evaluationDashboard(t *testing.T) (*Dashboard, string) {
	t.Helper()
	d, _ := testDashboard(t)
	dir := t.TempDir()
	if err := d.EnableEvaluation(dir); err != nil {
		t.Fatal(err)
	}
	return d, dir
}

func get(d *Dashboard, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
	return w
}

func TestEvaluationFilesServedWithTypesAndPolicy(t *testing.T) {
	d, dir := evaluationDashboard(t)
	os.WriteFile(filepath.Join(dir, "results.csv"), []byte(testCSV), 0o600)
	os.WriteFile(filepath.Join(dir, "results.svg"), []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), 0o600)

	csv := get(d, "/evaluation/results.csv")
	if csv.Code != 200 || csv.Header().Get("Content-Type") != "text/csv; charset=utf-8" ||
		!strings.HasPrefix(csv.Header().Get("Content-Disposition"), "attachment") || csv.Body.String() != testCSV {
		t.Fatalf("csv: %d %v", csv.Code, csv.Header())
	}
	svg := get(d, "/evaluation/results.svg")
	if svg.Code != 200 || svg.Header().Get("Content-Type") != "image/svg+xml" || svg.Header().Get("Content-Security-Policy") != svgPolicy {
		t.Fatalf("svg: %d %v", svg.Code, svg.Header())
	}
}

func TestEvaluationRejectsOtherPaths(t *testing.T) {
	d, dir := evaluationDashboard(t)
	outside := filepath.Join(t.TempDir(), "secret.csv")
	os.WriteFile(outside, []byte("secret"), 0o600)
	// A symlink named like an artifact must not lead outside the folder.
	if err := os.Symlink(outside, filepath.Join(dir, "results.csv")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "other.csv"), []byte("x"), 0o600)
	for _, path := range []string{
		"/evaluation/results.csv", "/evaluation/other.csv", "/evaluation/..%2fsecret.csv",
		"/evaluation/results.svg", "/evaluation/", "/evaluation/%2e%2e",
	} {
		if w := get(d, path); w.Code == 200 || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s: status %d body %q", path, w.Code, w.Body)
		}
	}
}

func TestEvaluationDisabledOrMissing(t *testing.T) {
	d, _ := testDashboard(t)
	if w := get(d, "/evaluation/results.csv"); w.Code != 404 {
		t.Fatalf("disabled: %d", w.Code)
	}
	var view evaluationView
	getData(t, d, "/api/v1/evaluation", &view)
	if view.Available || view.Summary != nil || len(view.Files) != 2 || view.Files[0].Available {
		t.Fatalf("view = %+v", view)
	}
}

func TestEvaluationAPISummarizesCSV(t *testing.T) {
	d, dir := evaluationDashboard(t)
	os.WriteFile(filepath.Join(dir, "results.csv"), []byte(testCSV), 0o600)
	var view evaluationView
	getData(t, d, "/api/v1/evaluation", &view)
	if !view.Available || view.Summary == nil {
		t.Fatalf("view = %+v", view)
	}
	s := *view.Summary
	// NaN and unparsable rows are skipped: rows (0.5,0.4,0.8) and (1.5,0.2,0.6).
	if s.Rows != 2 || s.DurationSeconds != 1.5 || !near(s.MeanFIFOIoU, 0.3) || !near(s.MeanAdaptiveIoU, 0.7) {
		t.Fatalf("summary = %+v", s)
	}
	if !view.Files[1].Available || view.Files[0].Available {
		t.Fatalf("files = %+v", view.Files)
	}
}

func TestEvaluationSummaryIgnoresForeignCSV(t *testing.T) {
	if s := summarizeEvaluation(strings.NewReader("a,b,c\n1,2,3\n")); s != nil {
		t.Fatalf("summary = %+v", s)
	}
}

func near(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

func TestEvaluationSummaryDropsOverflow(t *testing.T) {
	csv := "time_seconds,fifo_iou,adaptive_iou\n1,1e308,0.5\n2,1e308,0.5\n"
	if s := summarizeEvaluation(strings.NewReader(csv)); s != nil {
		t.Fatalf("summary = %+v, want nil for an overflowing mean", s)
	}
}
