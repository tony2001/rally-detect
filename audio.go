package rallydetect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"os/exec"
	"strconv"

	"github.com/madelynnblue/go-dsp/fft"
)

const (
	sampleRate = 16000
	winSize    = 512 // 32ms window (31.25 Hz per FFT bin)
	hopSize    = 320 // 20ms step (2x faster audio FFT, still 50 checks/sec)
	hzPerBin   = float64(sampleRate) / winSize
)

// Whistle is an audio candidate. Start and Duration are measured in seconds.
type Whistle struct {
	Start      float64
	Duration   float64
	BlastCount int
	PostMotion float64 // Average court motion one to five seconds after Start.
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
