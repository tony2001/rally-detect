// Package rallydetect estimates volleyball rallies and breaks from match footage.
package rallydetect

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
)

// Result contains the estimated intervals and the signals used to detect them.
type Result struct {
	Rallies         []Rally
	Breaks          []Break
	Whistles        []Whistle
	MotionThreshold float64
	FastVideoUsed   bool // True if motion came from the sparse scan.
}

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

func ffmpegError(err error, stderr string) error {
	if detail := strings.TrimSpace(stderr); detail != "" {
		return fmt.Errorf("ffmpeg: %w: %s", err, detail)
	}
	return fmt.Errorf("ffmpeg: %w", err)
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
