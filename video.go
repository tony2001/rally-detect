package rallydetect

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"
)

const (
	videoFPS = 2   // 2 FPS (0.5s per tick) — plenty for 4s–35s rallies
	frameW   = 128 // Smaller 128x72 grayscale frame = 9 KB per frame
	frameH   = 72
)

// Point is a location in the original video frame. X and Y range from 0 to 1
// and increase to the right and down from the upper-left corner.
type Point struct {
	X, Y float64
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
	videoStream string
}

func motionFilter(crop string, fps int) string {
	return fmt.Sprintf("fps=%d:start_time=0,crop=%s,scale=%d:%d:flags=fast_bilinear,format=gray",
		fps, crop, frameW, frameH)
}

func extractMotion(ctx context.Context, videoPath string, region motionRegion, progress *progressReport) (motionScan, error) {
	// Drop non-reference frames before scaling and cropping.
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-skip_frame", "noref",
		"-i", videoPath,
		"-an", "-sn", "-dn",
		"-vf", motionFilter(region.crop, videoFPS),
		"-f", "rawvideo", "-pix_fmt", "gray", "-")

	var decodeLog bytes.Buffer
	return readMotion(cmd, &decodeLog, region, videoFPS, progress)
}

func extractFastMotion(ctx context.Context, videoPath string, region motionRegion, progress *progressReport) (motionScan, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Keep independently decodable H.264 IDR pictures and their parameter sets.
	const idrFilter = "noise=amount=0:drop=not(key),filter_units=pass_types=5|7|8,h264_mp4toannexb"
	input := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "info", "-nostats", "-xerror",
		"-i", videoPath, "-an", "-sn", "-dn", "-c:v", "copy", "-bsf:v", idrFilter,
		"-avoid_negative_ts", "disabled", "-f", "nut", "-")
	var packetLog bytes.Buffer
	input.Stderr = &packetLog
	packets, err := input.StdoutPipe()
	if err != nil {
		return motionScan{}, err
	}
	if err := input.Start(); err != nil {
		return motionScan{}, ffmpegError(err, packetLog.String())
	}

	vf := "showinfo=checksum=0," + motionFilter(region.crop, 1)
	// Keep timestamps in the input media timeline through the packet pipe.
	decode := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "info", "-xerror", "-copyts",
		"-f", "nut", "-i", "-", "-vf", vf, "-f", "rawvideo", "-pix_fmt", "gray", "-")
	decode.Stdin = packets
	var decodeLog bytes.Buffer
	scan, decodeErr := readMotion(decode, &decodeLog, region, 1, progress)
	if decodeErr != nil {
		cancel()
	}
	packets.Close()
	inputErr := input.Wait()
	if decodeErr != nil {
		return motionScan{}, decodeErr
	}
	if inputErr != nil {
		return motionScan{}, ffmpegError(inputErr, packetLog.String())
	}
	if !hasDenseKeyframes(decodeLog.String()) {
		return motionScan{}, fmt.Errorf("independent video frames are too sparse")
	}
	if match := copiedVideoStreamRE.FindStringSubmatch(packetLog.String()); len(match) > 0 {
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

func readMotion(cmd *exec.Cmd, stderr *bytes.Buffer, region motionRegion, fps int, progress *progressReport) (motionScan, error) {
	cmd.Stderr = stderr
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
	// Average each frame with its available neighbors.
	smoothed := make([]float64, len(rawDiffs))
	for i := range rawDiffs {
		window := rawDiffs[max(0, i-1):min(len(rawDiffs), i+2)]
		var sum float64
		for _, diff := range window {
			sum += diff
		}
		smoothed[i] = sum / float64(len(window))
	}

	sorted := slices.Clone(smoothed)
	slices.Sort(sorted)
	median := sorted[len(sorted)/2]
	p80 := sorted[int(float64(len(sorted))*0.80)]

	activeThresh := median + (p80-median)*0.40
	if activeThresh < median*1.12 {
		activeThresh = median * 1.12
	}
	return smoothed, activeThresh
}

func fastScanHasEnoughCoverage(ctx context.Context, videoPath string, scan motionScan, audioDuration float64) bool {
	const tolerance = 2.0 // A sparse scan can end near the last IDR.
	scanEnd := float64(len(scan.diffs)) / videoFPS
	videoEnd, ok := videoCoverageEnd(ctx, videoPath, scan.videoStream)
	if !ok {
		// Use audio as an estimate when the video duration is unavailable.
		videoEnd = audioDuration
	}
	return math.Abs(scanEnd-videoEnd) <= tolerance
}

func videoCoverageEnd(ctx context.Context, videoPath, stream string) (float64, bool) {
	if stream == "" {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", stream,
		"-show_entries", "stream=start_time,duration:format=start_time,duration", "-of", "json", "-i", videoPath).Output()
	if err != nil {
		return 0, false
	}

	var metadata struct {
		Streams []struct {
			Start    string `json:"start_time"`
			Duration string `json:"duration"`
		} `json:"streams"`
		Format struct {
			Start    string `json:"start_time"`
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &metadata); err != nil || len(metadata.Streams) != 1 {
		return 0, false
	}
	videoStart, startErr := strconv.ParseFloat(metadata.Streams[0].Start, 64)
	videoDuration, durationErr := strconv.ParseFloat(metadata.Streams[0].Duration, 64)
	mediaStart, mediaErr := strconv.ParseFloat(metadata.Format.Start, 64)
	if startErr == nil && durationErr == nil && mediaErr == nil && videoDuration > 0 {
		end := videoStart - mediaStart + videoDuration
		if end > 0 && end <= math.MaxFloat64 {
			return end, true
		}
	}

	// The container can outlast the selected video. Use its duration as a
	// conservative coverage estimate when the track omits a duration.
	duration, err := strconv.ParseFloat(metadata.Format.Duration, 64)
	return duration, err == nil && duration > 0 && duration <= math.MaxFloat64
}
