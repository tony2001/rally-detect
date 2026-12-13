//go:build integration

package rallydetect

import (
	"context"
	"errors"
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
		"-f", "lavfi", "-i", "color=c=black:s=64x64:r=8:d=16",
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
				updates[len(updates)-1] != (Progress{Percent: 100, Phase: ProgressComplete}) {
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
