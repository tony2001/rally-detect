package rallydetect

import (
	"math"
	"slices"
	"sort"
)

const (
	autoServeDelay   = -1
	serveDelayCenter = 5.0
)

// Rally is an estimated play interval in seconds from the start of the video.
type Rally struct {
	Start     float64
	End       float64
	Source    string  // Signals used to detect the rally.
	AvgMotion float64 // Average court motion over the interval.
}

// BreakKind identifies the heuristic used to classify a stoppage.
type BreakKind string

const (
	// Timeout marks an estimated team timeout.
	Timeout BreakKind = "timeout"

	// SetBreak marks an estimated break between sets.
	SetBreak BreakKind = "set-break"
)

// Break is an estimated stoppage interval in seconds from the start of the video.
type Break struct {
	Kind       BreakKind
	Start      float64
	End        float64
	BlastCount int // Whistle blasts that started a timeout. Zero for a set break.
}

func motionInRange(motion []float64, start, end float64) []float64 {
	first := max(0, int(math.Floor(start*videoFPS)))
	last := min(len(motion)-1, int(math.Ceil(end*videoFPS)))
	if last <= first {
		return nil
	}
	return motion[first : last+1]
}

func avgMotionInRange(motion []float64, start, end float64) float64 {
	samples := motionInRange(motion, start, end)
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, sample := range samples {
		sum += sample
	}
	return sum / float64(len(samples))
}

func activeFractionInRange(motion []float64, threshold, start, end float64) float64 {
	samples := motionInRange(motion, start, end)
	if len(samples) == 0 {
		return 0
	}
	active := 0
	for _, sample := range samples {
		if sample > threshold {
			active++
		}
	}
	return float64(active) / float64(len(samples))
}

func breakHasCourtPause(motion []float64, thresh, start, end, serveDelay float64) bool {
	const (
		edgeSeconds   = 2.0
		resumeSeconds = 4.5
		activeCutoff  = 0.25
	)
	paused := activeFractionInRange(motion, thresh, start+edgeSeconds, end-edgeSeconds)
	resumeStart := end + max(1, serveDelay)
	resumed := activeFractionInRange(motion, thresh, resumeStart, resumeStart+resumeSeconds)
	return paused <= activeCutoff && resumed >= activeCutoff && resumed > paused
}

func estimateServeStart(motion []float64, whistleTime, threshold float64) float64 {
	const (
		searchRadius = 2.0
		motionFrames = 2 * videoFPS
	)
	preferred := whistleTime + serveDelayCenter
	first := max(0, int(math.Ceil((preferred-searchRadius)*videoFPS)))
	last := min(len(motion)-1, int(math.Floor((preferred+searchRadius)*videoFPS)))
	start := preferred
	best := math.Inf(-1)
	for i := first; i <= last; i++ {
		var before, after float64
		for j := range motionFrames {
			before += motion[max(0, i-j)]
			after += motion[min(len(motion)-1, i+j)]
		}
		t := float64(i) / videoFPS
		// Prefer a rise in court motion near the expected serve time.
		strength := (1.3*after-before)/motionFrames - 0.1*threshold*math.Abs(t-preferred)
		if strength > best {
			start, best = t, strength
		}
	}
	return start
}

type rallyCandidate struct {
	Rally
	whistleIndex int
}

func ralliesFromServeWhistles(whistles []Whistle, motion, regroupEnds []float64, motionThreshold float64, options Options) []rallyCandidate {
	candidates := make([]rallyCandidate, 0, len(whistles))
	for i, w := range whistles {
		start := w.Start + options.ServeDelay
		if options.ServeDelay == autoServeDelay {
			start = estimateServeStart(motion, w.Start, motionThreshold)
		}
		candidates = append(candidates, rallyCandidate{Rally: Rally{Start: start}, whistleIndex: i})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].Start < candidates[j].Start
	})

	var rallies []rallyCandidate
	var previousMotionEnd float64
	thresh := motionThreshold * options.MotionScale
	videoEnd := float64(len(motion)) / videoFPS
	for _, candidate := range candidates {
		start := candidate.Start
		if start >= videoEnd {
			break
		}
		if len(rallies) > 0 {
			previous := rallies[len(rallies)-1]
			if start < previous.End {
				continue
			}
			// A whistle inside the refined rally does not establish a new
			// serve within that rally's provisional motion interval.
			whistleStart := whistles[candidate.whistleIndex].Start
			if start < previousMotionEnd && previous.Start <= whistleStart && whistleStart < previous.End {
				continue
			}
		}

		limit := min(start+options.MaxRally, videoEnd)
		end := rallyMotionEnd(motion, start, limit, thresh)
		if end < start+options.MinRally {
			continue
		}

		candidate.End = refineRallyEnd(start, end, options.MinRally, regroupEnds)
		candidate.Source = "serve-whistle+motion"
		candidate.AvgMotion = avgMotionInRange(motion, start, candidate.End)
		rallies = append(rallies, candidate)
		previousMotionEnd = end
	}
	return rallies
}

// rallyMotionEnd returns the end of the motion interval, or zero when
// the motion after the estimated serve is too weak to open a rally.
func rallyMotionEnd(motion []float64, start, limit, threshold float64) float64 {
	first := int(math.Round(start * videoFPS))
	last := min(int(math.Round(limit*videoFPS)), len(motion)-1)
	if last <= first {
		return 0
	}

	// Require two active frames in the first three seconds after the estimated serve.
	active := 0
	for _, m := range motion[first:min(first+3*videoFPS, last+1)] {
		if m > threshold {
			active++
		}
	}
	if active < 2 {
		return 0
	}

	// Close the rally after two seconds below the motion threshold.
	lastActive := -1
	for i := first; i <= last; i++ {
		if motion[i] > threshold {
			lastActive = i
		} else if lastActive >= 0 && i-lastActive >= 2*videoFPS {
			break
		}
	}
	return min(float64(lastActive+1)/videoFPS, limit)
}

func refineRallyEnd(start, end, minRally float64, regroupEnds []float64) float64 {
	const regroupWindow = 16.0
	n := sort.SearchFloat64s(regroupEnds, start+minRally)
	if n < len(regroupEnds) && regroupEnds[n] < min(end, start+regroupWindow) {
		return regroupEnds[n]
	}
	return end
}

func breaksFromWhistles(whistles []Whistle, rallies []Rally, motion []float64, threshold, serveDelay float64) []Break {
	var breaks []Break
	for i := 0; i+1 < len(whistles); i++ {
		w, next := whistles[i], whistles[i+1]
		gapSamples := int64(math.Round((next.Start - w.Start) * sampleRate))
		b := Break{Start: w.Start, End: next.Start}
		switch {
		case gapSamples > 100*sampleRate:
			b.Kind = SetBreak
		case gapSamples >= 28*sampleRate && gapSamples <= 95*sampleRate && (w.BlastCount >= 2 || w.Duration >= 0.85):
			b.Kind, b.BlastCount = Timeout, w.BlastCount
		default:
			continue
		}
		if !breakHasCourtPause(motion, threshold, b.Start, b.End, serveDelay) {
			continue
		}
		overlapsRally := slices.ContainsFunc(rallies, func(r Rally) bool {
			return r.Start < b.End && b.Start < r.End
		})
		if !overlapsRally {
			breaks = append(breaks, b)
		}
	}
	return breaks
}

func summarizeDetection(whistles []Whistle, scan motionScan, fastVideoUsed bool, options Options) Result {
	motion, motionThresh := summarizeMotion(scan.diffs)

	for i := range whistles {
		start := whistles[i].Start
		whistles[i].PostMotion = avgMotionInRange(motion, start+1.0, start+5.0)
	}

	candidates := ralliesFromServeWhistles(whistles, motion, scan.regroupEnds, motionThresh, options)

	if fastVideoUsed {
		// A 1 FPS difference summarizes the second ending at its later frame.
		// Check the preceding half-second tick for candidates the first pass missed.
		alignedDiffs := slices.Concat(scan.diffs[1:], scan.diffs[len(scan.diffs)-1:])
		alignedMotion, alignedThreshold := summarizeMotion(alignedDiffs)
		additional := ralliesFromServeWhistles(whistles, alignedMotion, scan.regroupEnds, alignedThreshold, options)
		for _, candidate := range additional {
			if slices.ContainsFunc(candidates, func(r rallyCandidate) bool {
				return r.whistleIndex == candidate.whistleIndex || (r.Start < candidate.End && candidate.Start < r.End)
			}) {
				continue
			}
			candidate.AvgMotion = avgMotionInRange(motion, candidate.Start, candidate.End)
			candidates = append(candidates, candidate)
		}
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].Start < candidates[j].Start
		})
	}
	var rallies []Rally
	for _, candidate := range candidates {
		rallies = append(rallies, candidate.Rally)
	}

	serveDelay := options.ServeDelay
	if serveDelay == autoServeDelay {
		serveDelay = serveDelayCenter
	}
	breaks := breaksFromWhistles(whistles, rallies, motion, motionThresh, serveDelay)
	return Result{
		Rallies:         rallies,
		Breaks:          breaks,
		Whistles:        whistles,
		MotionThreshold: motionThresh,
		FastVideoUsed:   fastVideoUsed,
	}
}
