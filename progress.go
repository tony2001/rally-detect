package rallydetect

import (
	"context"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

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
