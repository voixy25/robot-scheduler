package dashboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/voixy25/robot-scheduler/internal/runstate"
)

func TestPageShowsRunContextLaunchSettingsAndThreshold(t *testing.T) {
	d, _ := apiDashboard(t)
	body := get(d, "/").Body.String()
	for _, want := range []string{
		`data-state="running"`, `<dt>Source <small>--source</small></dt><dd>live</dd>`, `<dd title="webcam:0">webcam:0</dd>`, `30 fps`, `udp://127.0.0.1:9`,
		`Launch settings <small>CLI only</small>`, `Restart robot-scheduler to change them.`,
		`name="motion_threshold" value="24"`, // the form shows the user's threshold
		`Backpressure is enforcing`, `/assets/live.js`, `data-k="rejected">2<`, `data-k="retries">5<`,
		`<td>person</td><td>2</td>`, `70.0 °C`, `data-chart="latency"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, `hx-trigger="every 1s"`) {
		t.Error("page must use the event stream, not 1 s polling")
	}
	if strings.Contains(body, "Controls locked") {
		t.Error("running page shows the finished banner")
	}
}

func TestFinishedPageLocksControlsWithBanner(t *testing.T) {
	d, _ := apiDashboard(t)
	d.Finish(2)
	body := get(d, "/").Body.String()
	for _, want := range []string{`data-state="finished"`, "Controls locked — run finished", "Restart robot-scheduler to run again.", "<fieldset disabled>", `data-live="final"`} {
		if !strings.Contains(body, want) {
			t.Errorf("finished page lacks %q", want)
		}
	}
}

func TestPageEvaluationSection(t *testing.T) {
	d, dir := evaluationDashboard(t)
	if body := get(d, "/").Body.String(); !strings.Contains(body, "No evaluation results yet.") {
		t.Fatal("missing unavailable note")
	}
	os.WriteFile(filepath.Join(dir, "results.csv"), []byte(testCSV), 0o600)
	os.WriteFile(filepath.Join(dir, "results.svg"), []byte("<svg/>"), 0o600)
	body := get(d, "/").Body.String()
	for _, want := range []string{`<img src="/evaluation/results.svg"`, `href="/evaluation/results.csv" download`, "0.700"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestPageKPIStripOutcomeBarAndLabelShares(t *testing.T) {
	d, _ := apiDashboard(t)
	body := get(d, "/").Body.String()
	for _, want := range []string{
		`class="kpis"`, `data-k="completed_fps"`, `data-k="derived.drop_rate_pct"`,
		`data-tone-k="latency_p95_ms"`, `data-tone-k="derived.overload_rate_pct"`,
		`class="outcome-bar"`, `data-seg="completed"`, `title="Completed: 4"`,
		`style="--share:100.0"`, `style="--share:50.0"`, // person 2 of top 2, dog 1
		`<td>person</td><td>2</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestPageHidesUnavailableSensorsAndCollapsesDisclosures(t *testing.T) {
	d, _ := apiDashboard(t)
	body := get(d, "/").Body.String()
	for _, want := range []string{
		`70.0 °C`, `GPU temp, CPU load, GPU load unavailable`,
		`<details class="launch">`, `<details class="about"`, `href="#stats"`, `href="#trends"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, unwanted := range []string{`<details class="launch" open>`, `class="banner"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("page still has %q", unwanted)
		}
	}
}

func TestEvaluationEmptyStateHasCopyableCommand(t *testing.T) {
	d, _ := evaluationDashboard(t)
	body := get(d, "/").Body.String()
	for _, want := range []string{`<code data-copy-source>robot-eval --input SESSION.rsf</code>`, `data-copy`, `/assets/ui.js`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestStatusViewTones(t *testing.T) {
	tests := []struct {
		value, warn, bad float64
		want             string
	}{{10, 250, 1000, ""}, {300, 250, 1000, "warn"}, {1200, 250, 1000, "bad"}}
	for _, tt := range tests {
		if got := tone(tt.value, tt.warn, tt.bad); got != tt.want {
			t.Errorf("tone(%v) = %q, want %q", tt.value, got, tt.want)
		}
	}
}

func TestIMUActiveNeedsIMUMotionSource(t *testing.T) {
	tests := []struct {
		m    runstate.Motion
		want bool
	}{
		{runstate.Motion{HasIMU: true, Source: "visual"}, false}, // video upload: zeroed IMU frames
		{runstate.Motion{HasIMU: true, Source: "imu+visual"}, true},
		{runstate.Motion{HasIMU: true, Source: "imu"}, true},
		{runstate.Motion{HasIMU: false, Source: "imu"}, false},
	}
	for _, tt := range tests {
		if got := imuActive(tt.m); got != tt.want {
			t.Errorf("imuActive(%+v) = %v, want %v", tt.m, got, tt.want)
		}
	}
}
