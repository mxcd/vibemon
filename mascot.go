package main

import (
	"fmt"
	"html/template"
	"strings"
)

// The dashboard's session mascots: a small orange pixel creature of our own, one per session on an
// account's row, in a pose per state. Each pose is drawn once as an SVG symbol in the page and
// reused with <use>; the page animates the working one with CSS alone.
//
// X is the body, O the eyes, Z the badge above it (the typing dots, the sleeper's z), so a state
// reads from the pose without colour or motion. 10 by 11 pixels, drawn at 2 px each.
var mascotPoses = map[string][]string{
	stateWorking: {
		"..........",
		"..Z..Z..Z.",
		"..........",
		".XXXXXXXX.",
		"XXXXXXXXXX",
		".XOXXXXOX.",
		".XXXXXXXX.",
		".XXXXXXXX.",
		".XXXXXXXX.",
		".X.X..X.X.",
		".X.X..X.X.",
	},
	stateAwake: {
		"..........",
		"..........",
		"..........",
		".XXXXXXXX.",
		".XOXXXXOX.",
		".XOXXXXOX.",
		"XXXXXXXXXX",
		".XXXXXXXX.",
		".XXXXXXXX.",
		".X.X..X.X.",
		".X.X..X.X.",
	},
	stateIdle: {
		"......ZZZZ",
		"........Z.",
		".......Z..",
		"......ZZZZ",
		"..........",
		".XXXXXXXX.",
		".XXXXXXXX.",
		".XOOXXOOX.",
		"XXXXXXXXXX",
		".XXXXXXXX.",
		".XXXXXXXX.",
	},
}

const mascotW, mascotH = 10, 11

// mascotFills colours each pixel class from the page's tokens, so dark mode recolours the symbols.
var mascotFills = []struct {
	pixel byte
	fill  string
}{
	{'X', "var(--mascot)"}, {'O', "var(--mascot-ink)"}, {'Z', "var(--muted)"},
}

// pixelPath is one path of unit squares for every pixel of art that is c, a run per row.
func pixelPath(art []string, c byte) string {
	var b strings.Builder
	for y, row := range art {
		for x := 0; x < len(row); {
			if row[x] != c {
				x++
				continue
			}
			w := 0
			for x+w < len(row) && row[x+w] == c {
				w++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", x, y, w, w)
			x += w
		}
	}
	return b.String()
}

// mascotDefs is the hidden SVG holding one symbol per pose, #m-working, #m-awake and #m-idle.
func mascotDefs() template.HTML {
	var b strings.Builder
	b.WriteString(`<svg width="0" height="0" style="position:absolute" aria-hidden="true" focusable="false"><defs>`)
	for _, state := range []string{stateWorking, stateAwake, stateIdle} {
		fmt.Fprintf(&b, `<symbol id="m-%s" viewBox="0 0 %d %d" shape-rendering="crispEdges">`, state, mascotW, mascotH)
		for _, f := range mascotFills {
			if d := pixelPath(mascotPoses[state], f.pixel); d != "" {
				fmt.Fprintf(&b, `<path d="%s" style="fill:%s"/>`, d, f.fill)
			}
		}
		b.WriteString(`</symbol>`)
	}
	b.WriteString(`</defs></svg>`)
	return template.HTML(b.String())
}
