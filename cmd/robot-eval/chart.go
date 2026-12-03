package main

import (
	"fmt"
	"os"
	"strings"
)

// writeSVG draws measured scores and reference lines without external plotting dependencies.
func writeSVG(path string, timeline []scoreFrame) error {
	const left, top, width, height = 80.0, 40.0, 860.0, 400.0
	var out strings.Builder
	out.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="1000" height="540" viewBox="0 0 1000 540"><rect width="100%" height="100%" fill="white"/><g font-family="sans-serif" font-size="14" fill="#20242b">`)
	out.WriteString(`<text x="80" y="23" font-size="17">Detection accuracy over time</text>`)
	for _, v := range []float64{0, .2, .4, .6, .8, .85, 1} {
		y := top + height*(1-v)
		color := "#ddd"
		dash := ""
		if v == .2 || v == .85 {
			color = "#777"
			dash = ` stroke-dasharray="5 5"`
		}
		fmt.Fprintf(&out, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="%s"%s/><text x="30" y="%.1f">%.0f%%</text>`, left, left+width, y, y, color, dash, y+5, v*100)
	}
	duration := timeline[len(timeline)-1].offset.Seconds()
	if duration <= 0 {
		duration = 1
	}

	for _, series := range []struct {
		adaptive bool
		color    string
	}{{false, "#c54b39"}, {true, "#176fbe"}} {
		out.WriteString(`<polyline fill="none" stroke="` + series.color + `" stroke-width="2" points="`)
		lastY := 0.0
		for i, point := range timeline {
			value := point.fifo
			if series.adaptive {
				value = point.adaptive
			}
			x := left + width*point.offset.Seconds()/duration
			y := top + height*(1-value)
			if i > 0 {
				fmt.Fprintf(&out, "%.1f,%.1f ", x, lastY)
			}
			fmt.Fprintf(&out, "%.1f,%.1f ", x, y)
			lastY = y
		}
		out.WriteString(`"/>`)
	}

	fmt.Fprintf(&out, `<text x="80" y="475">0 s</text><text x="850" y="475">%.2f s</text><text x="80" y="510" fill="#c54b39">FIFO</text><text x="160" y="510" fill="#176fbe">Adaptive</text><text x="300" y="510">Dashed lines: 20%% and 85%% reference only</text></g></svg>`, duration)
	return os.WriteFile(path, []byte(out.String()), 0600)
}
