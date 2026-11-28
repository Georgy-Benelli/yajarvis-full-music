package main

import (
	"fmt"
	"math"
)

func frame(rgb [3]float64, s *spectrum, animated bool, count int) []string {
	if rgb == [3]float64{} {
		rgb = [3]float64{.22, .22, .27}
	}
	// A dark album should keep its hue without disappearing at low band levels.
	if peak := max(rgb[0], rgb[1], rgb[2]); peak > 0 && peak < 0.60 {
		for i := range rgb {
			rgb[i] *= 0.60 / peak
		}
	}
	levels := [3]float64{s.history[0], math.Max(s.history[1], s.history[2]), s.history[3]}
	out := make([]string, count)
	for i := range out {
		brightness := .75
		if animated {
			brightness = .09 + .9*math.Pow(levels[i*3/count], 1.3)
		}
		out[i] = fmt.Sprintf("#%02x%02x%02x", int(rgb[0]*255*brightness), int(rgb[1]*255*brightness), int(rgb[2]*255*brightness))
	}
	return out
}
