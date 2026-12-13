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
	Percent      int    // Overall estimate, 0 to 100, or -1 when unknown.
	Phase        string // One of the Progress phase constants.
	PhasePercent int    // Estimate for Phase, 0 to 100, or -1 when indeterminate.
}

const (
	// ProgressScanning is the initial audio and video scan.
	ProgressScanning = "scanning"

	// ProgressFallback is the full video scan after an unsuccessful sparse scan.
	// PhasePercent restarts at zero when the duration is known.
	ProgressFallback = "full-scan fallback"

	// ProgressFinalizing is the calculation of rallies and breaks.
	ProgressFinalizing = "finalizing"

	// ProgressComplete indicates successful completion.
	ProgressComplete = "complete"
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
	p.update.PhasePercent = -1
	switch phase {
	case ProgressScanning, ProgressFallback:
		if p.duration > 0 {
			p.update.PhasePercent = 0
		}
		if phase == ProgressFallback {
			p.processed[progressVideo] = 0
		}
	case ProgressFinalizing:
		if p.duration > 0 {
			p.update.Percent = 99
		}
	case ProgressComplete:
		p.update.Percent = 100
		p.update.PhasePercent = 100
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
	videoPercent := min(99, int(100*(p.processed[progressVideo]/p.duration)))
	percent := min(videoPercent, int(100*(p.processed[progressAudio]/p.duration)))
	phasePercent := percent
	if p.update.Phase == ProgressFallback {
		phasePercent = videoPercent
	}
	if (percent > p.update.Percent || phasePercent > p.update.PhasePercent) && time.Since(p.last) >= 250*time.Millisecond {
		p.update.Percent = max(p.update.Percent, percent)
		p.update.PhasePercent = phasePercent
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
