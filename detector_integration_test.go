//go:build integration

package rallydetect

import (
	"context"
	"errors"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDetectUsesDefaultVideoTrack(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg is required")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	video := filepath.Join(t.TempDir(), "match.mp4")
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:r=8:d=20",
		"-f", "lavfi", "-i", "nullsrc=s=128x72:r=8:d=16,geq=lum='16+200*mod(floor(T),2)*between(T,6.5,12)':cb=128:cr=128",
		"-f", "lavfi", "-i", "aevalsrc='0.5*sin(2*PI*4000*t)*between(t,1.8,2.2)':s=16000:d=16",
		"-map", "0:v", "-map", "1:v", "-map", "2:a", "-disposition:v:0", "0", "-disposition:v:1", "default",
		"-c:v", "libx264", "-g", "4", "-sc_threshold", "0", "-c:a", "aac", video)
	if output, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(output), "Unknown encoder 'libx264'") {
			t.Skip("fixture generation requires libx264")
		}
		t.Fatalf("generate two-track fixture: %v\n%s", err, output)
	}

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "fast", fast: true},
		{name: "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			opts.FastVideo = tc.fast
			opts.ServeDelay = 5
			var updates []Progress
			opts.OnProgress = func(p Progress) { updates = append(updates, p) }
			result, err := Detect(ctx, video, opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(updates) < 3 || updates[0].Phase != ProgressScanning ||
				(updates[0].Percent != 0 && updates[0].Percent != -1) ||
				updates[len(updates)-1] != (Progress{Percent: 100, Phase: ProgressComplete, PhasePercent: 100}) {
				t.Fatalf("unexpected progress: %+v", updates)
			}
			for i, update := range updates[:len(updates)-1] {
				if update.Percent < -1 || update.Percent >= 100 || update.Percent > updates[i+1].Percent {
					t.Fatalf("unexpected progress: %+v", updates)
				}
			}
			if result.FastVideoUsed != tc.fast {
				t.Fatalf("FastVideoUsed = %t, want %t", result.FastVideoUsed, tc.fast)
			}
			if len(result.Whistles) != 1 || len(result.Rallies) != 1 {
				t.Fatalf("got %d whistles and %+v rallies, want one whistle and one rally", len(result.Whistles), result.Rallies)
			}
			if r := result.Rallies[0]; r.Start < 6.5 || r.Start > 7 || r.End < 11 || r.End > 14 {
				t.Fatalf("rally = %+v, want a start near 7s and an end near 12s", r)
			}
		})
	}

	for _, tc := range []struct {
		name, delay, videoTrack, audioTrack string
		whistleStart, rallyEnd              float64
	}{
		{name: "delayed audio", delay: "1.5", videoTrack: "0:v:1", audioTrack: "1:a", whistleStart: 3.3, rallyEnd: 13.25},
		{name: "delayed video", delay: "1.25", videoTrack: "1:v:1", audioTrack: "0:a", whistleStart: 1.8, rallyEnd: 14.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delayed := filepath.Join(t.TempDir(), "delayed.mp4")
			cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", video,
				"-itsoffset", tc.delay, "-i", video, "-map", tc.videoTrack, "-map", tc.audioTrack, "-c", "copy", delayed)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("delay fixture track: %v\n%s", err, output)
			}

			for _, fast := range []bool{false, true} {
				opts := DefaultOptions()
				opts.FastVideo = fast
				opts.ServeDelay = 5
				result, err := Detect(ctx, delayed, opts)
				if err != nil {
					t.Fatal(err)
				}
				if result.FastVideoUsed != fast {
					t.Fatalf("FastVideoUsed = %t, want %t", result.FastVideoUsed, fast)
				}
				if len(result.Whistles) != 1 || math.Abs(result.Whistles[0].Start-tc.whistleStart) > 0.1 {
					t.Fatalf("fast=%t: whistles = %+v, want one near %.1fs", fast, result.Whistles, tc.whistleStart)
				}
				if len(result.Rallies) != 1 || math.Abs(result.Rallies[0].End-tc.rallyEnd) > 0.6 {
					t.Fatalf("fast=%t: rallies = %+v, want one ending near %.2fs", fast, result.Rallies, tc.rallyEnd)
				}
			}
		})
	}

	t.Run("shorter audio", func(t *testing.T) {
		if _, err := exec.LookPath("ffprobe"); err != nil {
			t.Skip("FFprobe is required to verify video coverage")
		}

		dir := t.TempDir()
		audio := filepath.Join(dir, "audio.m4a")
		cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", video,
			"-map", "0:a", "-t", "10", "-c", "copy", audio)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shorten fixture audio: %v\n%s", err, output)
		}
		shorter := filepath.Join(dir, "shorter-audio.mp4")
		cmd = exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", video, "-i", audio,
			"-map", "0:v", "-map", "1:a", "-c", "copy", shorter)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("combine fixture tracks: %v\n%s", err, output)
		}

		opts := DefaultOptions()
		opts.ServeDelay = 5
		result, err := Detect(ctx, shorter, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !result.FastVideoUsed || len(result.Rallies) != 1 {
			t.Fatalf("FastVideoUsed = %t, rallies = %+v, want the fast scan and one rally", result.FastVideoUsed, result.Rallies)
		}
		incomplete := motionScan{diffs: make([]float64, 13*videoFPS), videoStream: "1"}
		if fastScanHasEnoughCoverage(ctx, shorter, incomplete, 10) {
			t.Fatal("an incomplete scan should fall back to the full video scan")
		}
	})

	t.Run("audio ends near the last keyframe", func(t *testing.T) {
		if _, err := exec.LookPath("ffprobe"); err != nil {
			t.Skip("FFprobe is required to verify video coverage")
		}

		sparseTail := filepath.Join(t.TempDir(), "sparse-tail.mp4")
		cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error",
			"-f", "lavfi", "-i", "nullsrc=s=128x72:r=8:d=18,geq=lum='16+200*mod(floor(T),2)*between(T,9,16)':cb=128:cr=128",
			"-f", "lavfi", "-i", "aevalsrc='0.5*sin(2*PI*4000*t)*between(t,4.5,4.9)':s=16000:d=12",
			"-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-g", "240", "-sc_threshold", "0",
			"-force_key_frames", "expr:gte(t,n_forced)*lt(t,12)", "-c:a", "aac", sparseTail)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate sparse-tail fixture: %v\n%s", err, output)
		}

		mkv := filepath.Join(t.TempDir(), "sparse-tail.mkv")
		cmd = exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", sparseTail,
			"-map", "0", "-c", "copy", mkv)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("remux sparse-tail fixture: %v\n%s", err, output)
		}

		for _, path := range []string{sparseTail, mkv} {
			t.Run(filepath.Ext(path), func(t *testing.T) {
				opts := DefaultOptions()
				opts.ServeDelay = 5
				result, err := Detect(ctx, path, opts)
				if err != nil {
					t.Fatal(err)
				}
				if result.FastVideoUsed || len(result.Rallies) != 1 || result.Rallies[0].End < 16 {
					t.Fatalf("FastVideoUsed = %t, rallies = %+v, want the full scan to find the rally through at least 16s",
						result.FastVideoUsed, result.Rallies)
				}
			})
		}
	})

	t.Run("complete Matroska scan", func(t *testing.T) {
		mkv := filepath.Join(t.TempDir(), "complete.mkv")
		cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", video,
			"-map", "0:v:1", "-map", "0:a", "-c", "copy", mkv)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("remux complete fixture: %v\n%s", err, output)
		}

		opts := DefaultOptions()
		opts.ServeDelay = 5
		result, err := Detect(ctx, mkv, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !result.FastVideoUsed || len(result.Rallies) != 1 {
			t.Fatalf("FastVideoUsed = %t, rallies = %+v, want the fast scan and one rally", result.FastVideoUsed, result.Rallies)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		opts := DefaultOptions()
		opts.OnProgress = func(p Progress) {
			if p.Phase == ProgressComplete {
				t.Error("canceled detection reported completion")
			}
			cancel()
		}
		if _, err := Detect(ctx, video, opts); !errors.Is(err, context.Canceled) {
			t.Fatalf("Detect error = %v, want context.Canceled", err)
		}
	})
}
