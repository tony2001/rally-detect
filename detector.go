// Package rallydetect estimates volleyball rallies and breaks from match footage.
package rallydetect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/madelynnblue/go-dsp/fft"
)

const (
	sampleRate = 16000
	winSize    = 512 // 32ms window (31.25 Hz per FFT bin)
	hopSize    = 320 // 20ms step (2x faster audio FFT, still 50 checks/sec)
	hzPerBin   = float64(sampleRate) / winSize

	videoFPS = 2   // 2 FPS (0.5s per tick) — plenty for 4s–35s rallies
	frameW   = 128 // Smaller 128x72 grayscale frame = 9 KB per frame
	frameH   = 72

	autoServeDelay   = -1
	serveDelayCenter = 5.0
)

// Whistle is an audio candidate. Start and Duration are measured in seconds.
type Whistle struct {
	Start      float64
	Duration   float64
	BlastCount int
	PostMotion float64 // Average court motion one to five seconds after Start.
}

// Rally is an estimated play interval in seconds from the start of the video.
type Rally struct {
	Start     float64
	End       float64
	Source    string
	AvgMotion float64
}

// BreakKind identifies the heuristic used to classify a stoppage.
type BreakKind string

const (
	Timeout  BreakKind = "timeout"
	SetBreak BreakKind = "set-break"
)

// Break is an estimated stoppage interval in seconds from the start of the video.
type Break struct {
	Kind       BreakKind
	Start      float64
	End        float64
	BlastCount int
}

// Result contains the estimated intervals and the signals used to detect them.
type Result struct {
	Rallies         []Rally
	Breaks          []Break
	Whistles        []Whistle
	MotionThreshold float64
	FastVideoUsed   bool // True if motion came from the sparse scan.
}

// Point is a location in the original video, normalized to the frame width and height.
type Point struct {
	X, Y float64
}

// Progress describes the estimated completion of a detection run.
type Progress struct {
	Percent int    // 0 to 100, or -1 when the duration is unknown.
	Phase   string // One of the Progress phase constants.
}

const (
	ProgressScanning   = "scanning"
	ProgressFallback   = "full-scan fallback"
	ProgressFinalizing = "finalizing"
	ProgressComplete   = "complete"
)

// Options configures detection. Start with DefaultOptions and override fields as needed.
// Durations are in seconds and frequencies are in hertz.
// Whistle band bounds round to the nearest FFT bins. The DC bin is ignored.
type Options struct {
	Court       []Point // Four perimeter-ordered corners. When set, the court defines the crop.
	FastVideo   bool    // Try decoding only independent H.264 frames for court motion.
	Sensitivity string
	Crop        string // FFmpeg crop expression (w:h:x:y).
	MinHz       float64
	MaxHz       float64
	MinRally    float64
	MaxRally    float64
	ServeDelay  float64 // Seconds from the whistle to the estimated serve, or -1 to estimate from motion.
	MotionScale float64 // Court motion threshold multiplier.

	// OnProgress receives serial updates during Detect. It can be called from
	// a worker goroutine and should return promptly. Nil disables reporting.
	OnProgress func(Progress) `json:"-" xml:"-"`
}

// DefaultOptions returns the detector's default settings.
func DefaultOptions() Options {
	return Options{
		FastVideo:   true,
		Sensitivity: "medium",
		Crop:        "iw*0.75:ih*0.65:iw*0.125:ih*0.20",
		MinHz:       2400,
		MaxHz:       4400,
		MinRally:    3.5,
		MaxRally:    35,
		ServeDelay:  autoServeDelay,
		MotionScale: 0.8,
	}
}

type preset struct {
	Ratio  float64
	Energy float64
	MinDur float64
}

var presets = map[string]preset{
	"low":    {Ratio: 6.0, Energy: 1.2, MinDur: 0.35},
	"medium": {Ratio: 3.5, Energy: 0.4, MinDur: 0.24},
	"high":   {Ratio: 1.8, Energy: 0.12, MinDur: 0.16},
}

func extractWhistles(ctx context.Context, videoPath string, cfg preset, minHz, maxHz float64, progress *progressReport) ([]Whistle, float64, error) {
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Fill any leading audio gap so PCM samples are timed from the media start.
	cmd := exec.CommandContext(processCtx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-i", videoPath, "-vn", "-af", "aresample=async=1:first_pts=0",
		"-ac", "1", "-ar", strconv.Itoa(sampleRate), "-f", "s16le", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, ffmpegError(err, stderr.String())
	}

	whistles, duration, readErr := scanWhistles(ctx, bufio.NewReader(stdout), cfg, minHz, maxHz, progress)
	if readErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if readErr != nil {
		return nil, 0, readErr
	}
	if waitErr != nil {
		return nil, 0, ffmpegError(waitErr, stderr.String())
	}
	return whistles, duration, nil
}

func scanWhistles(ctx context.Context, input io.Reader, cfg preset, minHz, maxHz float64, progress *progressReport) ([]Whistle, float64, error) {
	minBin := max(1, int(math.Round(minHz/hzPerBin)))
	maxBin := int(math.Round(maxHz / hzPerBin))
	// Include requested edge bins while keeping the usual background band.
	firstBin := min(10, minBin)
	lastBin := max(winSize/2-1, maxBin)

	window := make([]float64, winSize)
	for i := range window {
		window[i] = 0.5 * (1 - math.Cos(2*math.Pi*float64(i)/float64(winSize-1)))
	}

	type segment struct{ start, end float64 }
	var segments []segment
	segStart, segLast := -1.0, -1.0

	var pcm [winSize * 2]byte
	var frame [winSize]float64
	next := pcm[:]
	var samplesRead int64
	for pos := int64(0); ; pos += hopSize {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		n, err := io.ReadFull(input, next)
		samplesRead += int64(n / 2)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if n%2 != 0 {
				return nil, 0, fmt.Errorf("read PCM: %w", io.ErrUnexpectedEOF)
			}
			break
		}
		if err != nil {
			return nil, 0, fmt.Errorf("read PCM: %w", err)
		}

		if progress != nil && pos%(10*hopSize) == 0 {
			progress.advance(progressAudio, float64(samplesRead)/sampleRate)
		}
		t := float64(pos) / sampleRate
		for i := range frame {
			sample := int16(binary.LittleEndian.Uint16(pcm[2*i:]))
			frame[i] = (float64(sample) / 32768.0) * window[i]
		}

		spectrum := fft.FFTReal(frame[:])
		var inBand, outBand float64
		for bin := firstBin; bin <= lastBin; bin++ {
			mag := cmplx.Abs(spectrum[bin])
			power := mag * mag
			if bin >= minBin && bin <= maxBin {
				inBand += power
			} else {
				outBand += power
			}
		}

		ratio := inBand / (outBand + 1e-9)
		if ratio >= cfg.Ratio && inBand >= cfg.Energy {
			if segStart < 0 {
				segStart = t
			}
			segLast = t
		} else if segStart >= 0 && (t-segLast) > 0.08 {
			if (segLast - segStart) >= cfg.MinDur {
				segments = append(segments, segment{start: segStart, end: segLast})
			}
			segStart = -1.0
		}

		// Retain the overlap and read only the next hop.
		copy(pcm[:], pcm[2*hopSize:])
		next = pcm[2*(winSize-hopSize):]
	}
	if segStart >= 0 && (segLast-segStart) >= cfg.MinDur {
		segments = append(segments, segment{start: segStart, end: segLast})
	}

	var whistles []Whistle
	for _, seg := range segments {
		if len(whistles) > 0 && (seg.start-(whistles[len(whistles)-1].Start+whistles[len(whistles)-1].Duration)) <= 1.5 {
			last := &whistles[len(whistles)-1]
			last.Duration = seg.end - last.Start
			last.BlastCount++
		} else {
			whistles = append(whistles, Whistle{
				Start:      seg.start,
				Duration:   seg.end - seg.start,
				BlastCount: 1,
			})
		}
	}
	return whistles, float64(samplesRead) / sampleRate, nil
}

type motionRegion struct {
	crop      string
	pixels    []int
	farPixels []int
}

func courtMotionRegion(crop string, court []Point) (motionRegion, error) {
	region := motionRegion{crop: crop}
	if len(court) == 0 {
		return region, nil
	}
	if len(court) != 4 {
		return motionRegion{}, fmt.Errorf("court must have four corners")
	}

	left, top, right, bottom := 1.0, 1.0, 0.0, 0.0
	for _, p := range court {
		if !(p.X >= 0 && p.X <= 1 && p.Y >= 0 && p.Y <= 1) {
			return motionRegion{}, fmt.Errorf("court coordinates must be between 0 and 1")
		}
		left, top = min(left, p.X), min(top, p.Y)
		right, bottom = max(right, p.X), max(bottom, p.Y)
	}
	direction := cross(court[0], court[1], court[2])
	for i, p := range court {
		if cross(p, court[(i+1)%4], court[(i+2)%4])*direction <= 0 {
			return motionRegion{}, fmt.Errorf("court corners must form a convex quadrilateral in perimeter order")
		}
	}

	width, height := right-left, bottom-top
	const farCourtFraction = 0.35 // Upper part of the outlined court in image coordinates.
	for i := range frameW * frameH {
		p := Point{
			X: left + (float64(i%frameW)+0.5)*width/frameW,
			Y: top + (float64(i/frameW)+0.5)*height/frameH,
		}
		inside := true
		for j, a := range court {
			if cross(a, court[(j+1)%4], p)*direction < 0 {
				inside = false
				break
			}
		}
		if inside {
			region.pixels = append(region.pixels, i)
			if p.Y <= top+height*farCourtFraction {
				region.farPixels = append(region.farPixels, i)
			}
		}
	}
	if len(region.pixels) == 0 {
		return motionRegion{}, fmt.Errorf("court is too small for the motion analysis frame")
	}
	region.crop = fmt.Sprintf("iw*%.9f:ih*%.9f:iw*%.9f:ih*%.9f", width, height, left, top)
	return region, nil
}

func cross(a, b, p Point) float64 {
	return (b.X-a.X)*(p.Y-a.Y) - (b.Y-a.Y)*(p.X-a.X)
}

type motionScan struct {
	diffs       []float64
	regroupEnds []float64
	log         string
	videoStream string
}

func extractMotion(ctx context.Context, videoPath string, region motionRegion, progress *progressReport) (motionScan, error) {
	// Drop non-reference frames before scaling and cropping.
	vf := fmt.Sprintf("fps=%d:start_time=0,crop=%s,scale=%d:%d:flags=fast_bilinear,format=gray",
		videoFPS, region.crop, frameW, frameH)

	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-skip_frame", "noref",
		"-i", videoPath,
		"-an", "-sn", "-dn",
		"-vf", vf,
		"-f", "rawvideo", "-pix_fmt", "gray", "-")

	return readMotion(cmd, region, videoFPS, progress)
}

func extractFastMotion(ctx context.Context, videoPath string, region motionRegion, progress *progressReport) (motionScan, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Keep independently decodable H.264 IDR pictures and their parameter sets.
	const idrFilter = "noise=amount=0:drop=not(key),filter_units=pass_types=5|7|8,h264_mp4toannexb"
	input := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "info", "-nostats", "-xerror",
		"-i", videoPath, "-an", "-sn", "-dn", "-c:v", "copy", "-bsf:v", idrFilter,
		"-avoid_negative_ts", "disabled", "-f", "nut", "-")
	var stderr bytes.Buffer
	input.Stderr = &stderr
	packets, err := input.StdoutPipe()
	if err != nil {
		return motionScan{}, err
	}
	if err := input.Start(); err != nil {
		return motionScan{}, ffmpegError(err, stderr.String())
	}

	vf := fmt.Sprintf("showinfo=checksum=0,fps=1:start_time=0,crop=%s,scale=%d:%d:flags=fast_bilinear,format=gray",
		region.crop, frameW, frameH)
	// Keep timestamps in the input media timeline through the packet pipe.
	decode := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "info", "-xerror", "-copyts",
		"-f", "nut", "-i", "-", "-vf", vf, "-f", "rawvideo", "-pix_fmt", "gray", "-")
	decode.Stdin = packets
	scan, decodeErr := readMotion(decode, region, 1, progress)
	if decodeErr != nil {
		cancel()
	}
	packets.Close()
	inputErr := input.Wait()
	if decodeErr != nil {
		return motionScan{}, decodeErr
	}
	if inputErr != nil {
		return motionScan{}, ffmpegError(inputErr, stderr.String())
	}
	if !hasDenseKeyframes(scan.log) {
		return motionScan{}, fmt.Errorf("independent video frames are too sparse")
	}
	if match := copiedVideoStreamRE.FindStringSubmatch(stderr.String()); len(match) > 0 {
		scan.videoStream = match[1]
	}

	// Repeat each 1 FPS motion value on the detector's 2 FPS time grid.
	motion := make([]float64, 0, len(scan.diffs)*videoFPS)
	for _, diff := range scan.diffs {
		for range videoFPS {
			motion = append(motion, diff)
		}
	}
	scan.diffs = motion
	return scan, nil
}

var copiedVideoStreamRE = regexp.MustCompile(`(?m)^\s*Stream #0:(\d+) -> #0:0 \(copy\)`)

var frameTimeRE = regexp.MustCompile(`\bpts_time:\s*(\S+)`)

func hasDenseKeyframes(log string) bool {
	const maxGap = 1.5 // Seconds between independently decoded frames.
	matches := frameTimeRE.FindAllStringSubmatch(log, -1)
	if len(matches) < 2 {
		return false
	}
	previous := 0.0
	for i, match := range matches {
		seconds, err := strconv.ParseFloat(match[1], 64)
		gap := seconds - previous
		if err != nil || !(gap >= 0 && gap <= maxGap) || (i > 0 && gap == 0) {
			return false
		}
		previous = seconds
	}
	return true
}

func readMotion(cmd *exec.Cmd, region motionRegion, fps int, progress *progressReport) (motionScan, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return motionScan{}, err
	}
	if err := cmd.Start(); err != nil {
		return motionScan{}, ffmpegError(err, stderr.String())
	}

	frameBytes := frameW * frameH
	pixels := region.pixels
	if pixels == nil {
		pixels = make([]int, frameBytes)
		for i := range pixels {
			pixels[i] = i
		}
	}
	prev := make([]byte, frameBytes)
	curr := make([]byte, frameBytes)

	var scan motionScan
	var farFrames []byte
	var readErr error
	for {
		_, readErr = io.ReadFull(stdout, curr)
		if readErr != nil {
			break
		}
		frame := len(scan.diffs)
		progress.advance(progressVideo, float64(frame+1)/float64(fps))
		if frame == 0 {
			scan.diffs = append(scan.diffs, 0)
		} else {
			var diffSum int
			for _, i := range pixels {
				d := int(curr[i]) - int(prev[i])
				if d < 0 {
					d = -d
				}
				diffSum += d
			}
			scan.diffs = append(scan.diffs, float64(diffSum)/float64(len(pixels)))
		}
		if frame%fps == 0 {
			for _, i := range region.farPixels {
				farFrames = append(farFrames, curr[i])
			}
		}
		prev, curr = curr, prev
	}
	stdout.Close()
	if err := cmd.Wait(); err != nil {
		return motionScan{}, ffmpegError(err, stderr.String())
	}
	if len(scan.diffs) == 0 || readErr != io.EOF {
		return motionScan{}, readErr
	}
	scan.regroupEnds = courtRegroupEnds(farFrames, region.farPixels)
	scan.log = stderr.String()
	return scan, nil
}

func courtRegroupEnds(frames []byte, pixels []int) []float64 {
	const (
		backgroundStride = 13 // Take a background sample every 13 seconds.
		foregroundDelta  = 20 // A player pixel is darker than the background.
		span             = 3  // Compare three seconds on each side.
	)
	if len(pixels) == 0 {
		return nil
	}
	frameCount := len(frames) / len(pixels)
	if frameCount < 2*span+1 {
		return nil
	}

	background := make([]byte, len(pixels))
	sample := make([]byte, 0, (frameCount+backgroundStride-1)/backgroundStride)
	for i := range pixels {
		sample = sample[:0]
		for frame := 0; frame < frameCount; frame += backgroundStride {
			sample = append(sample, frames[frame*len(pixels)+i])
		}
		slices.Sort(sample)
		mid := len(sample) / 2
		background[i] = sample[mid]
		if len(sample)%2 == 0 {
			background[i] = byte((int(sample[mid-1]) + int(sample[mid])) / 2)
		}
	}

	widths := make([]float64, frameCount)
	var observed []float64
	for frame := range widths {
		var n, sum, squares float64
		for i, pixel := range pixels {
			if int(background[i])-int(frames[frame*len(pixels)+i]) >= foregroundDelta {
				x := float64(pixel % frameW)
				n++
				sum += x
				squares += x * x
			}
		}
		if n < 3 {
			widths[frame] = math.NaN()
			continue
		}
		widths[frame] = math.Sqrt(max(0, squares/n-(sum/n)*(sum/n)))
		observed = append(observed, widths[frame])
	}
	if len(observed) < 2*span+1 {
		return nil
	}
	sort.Float64s(observed)
	spread := observed[(len(observed)-1)*3/4] - observed[(len(observed)-1)/4]
	if spread <= 0 {
		return nil
	}

	var ends []float64
	for i := span; i+span < len(widths); i++ {
		var contraction float64
		for j := 1; j <= span; j++ {
			contraction += widths[i-j] - widths[i+j]
		}
		if contraction/float64(span) > spread {
			ends = append(ends, float64(i-1))
		}
	}
	return ends
}

func summarizeMotion(rawDiffs []float64) ([]float64, float64) {
	// 3-frame (1.5s) moving average at 2 FPS
	smoothed := make([]float64, len(rawDiffs))
	for i := range rawDiffs {
		sum, count := 0.0, 0.0
		for j := i - 1; j <= i+1; j++ {
			if j >= 0 && j < len(rawDiffs) {
				sum += rawDiffs[j]
				count++
			}
		}
		smoothed[i] = sum / count
	}

	sorted := make([]float64, len(smoothed))
	copy(sorted, smoothed)
	sort.Float64s(sorted)
	median := sorted[len(sorted)/2]
	p80 := sorted[int(float64(len(sorted))*0.80)]

	activeThresh := median + (p80-median)*0.40
	if activeThresh < median*1.12 {
		activeThresh = median * 1.12
	}
	return smoothed, activeThresh
}

func ffmpegError(err error, stderr string) error {
	if detail := strings.TrimSpace(stderr); detail != "" {
		return fmt.Errorf("ffmpeg: %w: %s", err, detail)
	}
	return fmt.Errorf("ffmpeg: %w", err)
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

func ralliesFromServeWhistles(whistles []Whistle, motion []float64, motionThreshold float64, options Options) []rallyCandidate {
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
	thresh := motionThreshold * options.MotionScale
	videoEnd := float64(len(motion)) / videoFPS
	for _, candidate := range candidates {
		start := candidate.Start
		if start >= videoEnd {
			break
		}
		// Ignore whistles whose estimated start falls inside an ongoing rally.
		if len(rallies) > 0 && start < rallies[len(rallies)-1].End {
			continue
		}

		limit := min(start+options.MaxRally, videoEnd)
		first := int(math.Round(start * videoFPS))
		last := min(int(math.Round(limit*videoFPS)), len(motion)-1)
		if last <= first {
			continue
		}

		// Require two active frames in the first three seconds after the estimated serve.
		active := 0
		for _, m := range motion[first:min(first+3*videoFPS, last+1)] {
			if m > thresh {
				active++
			}
		}
		if active < 2 {
			continue
		}

		// Close the rally after two seconds below the motion threshold.
		lastActive := -1
		for idx := first; idx <= last; idx++ {
			if motion[idx] > thresh {
				lastActive = idx
			} else if lastActive >= 0 && idx-lastActive >= 2*videoFPS {
				break
			}
		}
		end := min(float64(lastActive+1)/videoFPS, limit)
		if end-start >= options.MinRally {
			candidate.End = end
			candidate.Source = "serve-whistle+motion"
			candidate.AvgMotion = avgMotionInRange(motion, start, end)
			rallies = append(rallies, candidate)
		}
	}
	return rallies
}

func refineRallyEnds(rallies []rallyCandidate, motion, regroupEnds []float64, minRally float64) {
	const regroupWindow = 16.0
	for i := range rallies {
		rally := &rallies[i]
		n := sort.SearchFloat64s(regroupEnds, rally.Start+minRally)
		if n < len(regroupEnds) && regroupEnds[n] < min(rally.End, rally.Start+regroupWindow) {
			rally.End = regroupEnds[n]
			rally.AvgMotion = avgMotionInRange(motion, rally.Start, rally.End)
		}
	}
}

func breaksFromWhistles(whistles []Whistle, rallies []Rally, motion []float64, threshold, serveDelay float64) []Break {
	var breaks []Break
	for i := 0; i+1 < len(whistles); i++ {
		w, next := whistles[i], whistles[i+1]
		gap := next.Start - w.Start
		b := Break{Start: w.Start, End: next.Start}
		switch {
		case gap > 100:
			b.Kind = SetBreak
		case gap >= 28 && gap <= 95 && (w.BlastCount >= 2 || w.Duration >= 0.85):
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

type progressTrack int

const (
	progressAudio progressTrack = iota
	progressVideo
)

type progressReport struct {
	callback func(Progress)
	duration float64

	mu        sync.Mutex
	processed [2]float64
	update    Progress
	last      time.Time
}

func newProgressReport(ctx context.Context, videoPath string, callback func(Progress)) *progressReport {
	if callback == nil {
		return nil
	}

	// Duration metadata is optional. A failed probe leaves progress indeterminate.
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", "-i", videoPath).Output()
	duration, parseErr := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	percent := 0
	if err != nil || parseErr != nil || !(duration > 0 && duration <= math.MaxFloat64) {
		duration = 0
		percent = -1
	}
	return &progressReport{callback: callback, duration: duration, update: Progress{Percent: percent}}
}

func (p *progressReport) phase(phase string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.update.Phase = phase
	if phase == ProgressFallback {
		p.processed[progressVideo] = 0
	}
	if phase == ProgressFinalizing && p.duration > 0 {
		p.update.Percent = 99
	}
	if phase == ProgressComplete {
		p.update.Percent = 100
	}
	p.emit()
}

func (p *progressReport) advance(track progressTrack, seconds float64) {
	if p == nil || p.duration == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.processed[track] = min(seconds, p.duration)
	percent := min(99, int(100*(min(p.processed[progressAudio], p.processed[progressVideo])/p.duration)))
	if percent > p.update.Percent && time.Since(p.last) >= 250*time.Millisecond {
		p.update.Percent = percent
		p.emit()
	}
}

func (p *progressReport) finishTrack(track progressTrack) {
	if p != nil {
		p.advance(track, p.duration)
	}
}

// emit is called with mu held so callbacks are serialized.
func (p *progressReport) emit() {
	p.last = time.Now()
	p.callback(p.update)
}

func fastScanNeedsFallback(ctx context.Context, videoPath string, scan motionScan, audioDuration float64) bool {
	const tolerance = 2.0 // A sparse scan can end near the last IDR.
	scanEnd := float64(len(scan.diffs)) / videoFPS
	if math.Abs(scanEnd-audioDuration) <= tolerance {
		return false
	}

	// Audio can end before or after the selected video track.
	if videoEnd, ok := selectedVideoEnd(ctx, videoPath, scan.videoStream); ok {
		return math.Abs(scanEnd-videoEnd) > tolerance
	}
	return true
}

func selectedVideoEnd(ctx context.Context, videoPath, stream string) (float64, bool) {
	if stream == "" {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", stream,
		"-show_entries", "stream=start_time,duration:format=start_time", "-of", "json", "-i", videoPath).Output()
	if err != nil {
		return 0, false
	}

	var metadata struct {
		Streams []struct {
			Start    string `json:"start_time"`
			Duration string `json:"duration"`
		} `json:"streams"`
		Format struct {
			Start string `json:"start_time"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &metadata); err != nil || len(metadata.Streams) != 1 {
		return 0, false
	}
	videoStart, startErr := strconv.ParseFloat(metadata.Streams[0].Start, 64)
	videoDuration, durationErr := strconv.ParseFloat(metadata.Streams[0].Duration, 64)
	mediaStart, mediaErr := strconv.ParseFloat(metadata.Format.Start, 64)
	if startErr != nil || durationErr != nil || mediaErr != nil || !(videoDuration > 0) {
		return 0, false
	}
	end := videoStart - mediaStart + videoDuration
	return end, end > 0 && end <= math.MaxFloat64
}

// Detect analyzes a video using FFmpeg on PATH. The caller can cancel work via ctx.
func Detect(ctx context.Context, videoPath string, options Options) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if videoPath == "" {
		return Result{}, fmt.Errorf("video path is empty")
	}

	cfg, ok := presets[strings.ToLower(options.Sensitivity)]
	if !ok {
		return Result{}, fmt.Errorf("invalid sensitivity %q: choose low, medium, or high", options.Sensitivity)
	}
	if !(options.MinHz >= 0 && options.MaxHz > options.MinHz && options.MaxHz <= sampleRate/2) {
		return Result{}, fmt.Errorf("whistle frequencies must be ordered and between 0 and %d Hz", sampleRate/2)
	}
	if options.MaxHz < hzPerBin/2 {
		return Result{}, fmt.Errorf("whistle band must reach at least %.3f Hz to include a non-DC bin", hzPerBin/2)
	}
	if !(options.MinRally > 0 && options.MaxRally >= options.MinRally && options.MaxRally <= math.MaxFloat64) {
		return Result{}, fmt.Errorf("rally durations must be finite, positive, and ordered")
	}
	if options.ServeDelay != autoServeDelay && !(options.ServeDelay >= 0 && options.ServeDelay <= math.MaxFloat64) {
		return Result{}, fmt.Errorf("serve delay must be -1 for automatic timing or finite and nonnegative")
	}
	if !(options.MotionScale > 0 && options.MotionScale <= math.MaxFloat64) {
		return Result{}, fmt.Errorf("motion scale must be finite and positive")
	}

	region, err := courtMotionRegion(options.Crop, options.Court)
	if err != nil {
		return Result{}, err
	}

	progress := newProgressReport(ctx, videoPath, options.OnProgress)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	progress.phase(ProgressScanning)

	var whistles []Whistle
	var audioDuration float64
	var scan motionScan
	var fastVideoUsed bool
	workCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var wg sync.WaitGroup
	wg.Go(func() {
		var err error
		whistles, audioDuration, err = extractWhistles(workCtx, videoPath, cfg, options.MinHz, options.MaxHz, progress)
		if err != nil {
			cancel(fmt.Errorf("audio: %w", err))
			return
		}
		progress.finishTrack(progressAudio)
	})
	wg.Go(func() {
		var err error
		if options.FastVideo {
			fastScan, fastErr := extractFastMotion(workCtx, videoPath, region, progress)
			if fastErr == nil {
				scan = fastScan
				fastVideoUsed = true
				progress.finishTrack(progressVideo)
				return
			}
			if workCtx.Err() != nil {
				return
			}
			progress.phase(ProgressFallback)
		}
		scan, err = extractMotion(workCtx, videoPath, region, progress)
		if err != nil {
			cancel(fmt.Errorf("video: %w", err))
			return
		}
		progress.finishTrack(progressVideo)
	})
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := context.Cause(workCtx); err != nil {
		return Result{}, err
	}
	if fastVideoUsed && fastScanNeedsFallback(ctx, videoPath, scan, audioDuration) {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		progress.phase(ProgressFallback)
		var err error
		scan, err = extractMotion(ctx, videoPath, region, progress)
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if err != nil {
			return Result{}, fmt.Errorf("video: %w", err)
		}
		fastVideoUsed = false
	}
	progress.phase(ProgressFinalizing)
	result := summarizeDetection(whistles, scan, fastVideoUsed, options)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	progress.phase(ProgressComplete)
	return result, nil
}

func summarizeDetection(whistles []Whistle, scan motionScan, fastVideoUsed bool, options Options) Result {
	motion, motionThresh := summarizeMotion(scan.diffs)

	for i := range whistles {
		start := whistles[i].Start
		whistles[i].PostMotion = avgMotionInRange(motion, start+1.0, start+5.0)
	}

	candidates := ralliesFromServeWhistles(whistles, motion, motionThresh, options)
	refineRallyEnds(candidates, motion, scan.regroupEnds, options.MinRally)

	if fastVideoUsed {
		// A 1 FPS difference summarizes the second ending at its later frame.
		// Check the preceding half-second tick for candidates the first pass missed.
		alignedDiffs := slices.Concat(scan.diffs[1:], scan.diffs[len(scan.diffs)-1:])
		alignedMotion, alignedThreshold := summarizeMotion(alignedDiffs)
		additional := ralliesFromServeWhistles(whistles, alignedMotion, alignedThreshold, options)
		refineRallyEnds(additional, alignedMotion, scan.regroupEnds, options.MinRally)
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
