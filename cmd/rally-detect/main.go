package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/tony2001/rally-detect"
)

func formatTime(sec float64) string {
	centiseconds := int64(math.Round(max(0, sec) * 100))
	return fmt.Sprintf("%02d:%02d.%02d", centiseconds/6000, centiseconds/100%60, centiseconds%100)
}

func parseCourt(value string) ([]rallydetect.Point, error) {
	pairs := strings.Split(value, ":")
	if len(pairs) != 4 {
		return nil, fmt.Errorf("expected four court corners as x,y:x,y:x,y:x,y")
	}
	court := make([]rallydetect.Point, len(pairs))
	for i, pair := range pairs {
		x, y, ok := strings.Cut(pair, ",")
		px, xErr := strconv.ParseFloat(strings.TrimSpace(x), 64)
		py, yErr := strconv.ParseFloat(strings.TrimSpace(y), 64)
		if !ok || xErr != nil || yErr != nil {
			return nil, fmt.Errorf("invalid court corner %q", pair)
		}
		court[i] = rallydetect.Point{X: px, Y: py}
	}
	return court, nil
}

func main() {
	options := rallydetect.DefaultOptions()
	flag.Func("court", "Four normalized court corners in perimeter order, as x,y:x,y:x,y:x,y", func(value string) error {
		court, err := parseCourt(value)
		if err == nil {
			options.Court = court
		}
		return err
	})
	flag.BoolVar(&options.FastVideo, "fast-video", options.FastVideo, "Try a sparse scan of the original H.264 video")
	slowVideo := flag.Bool("slow-video", false, "Use the full video scan")
	flag.StringVar(&options.Sensitivity, "sensitivity", options.Sensitivity, "Whistle sensitivity: low, medium, high")
	flag.StringVar(&options.Crop, "crop", options.Crop, "FFmpeg court crop (w:h:x:y)")
	flag.Float64Var(&options.MinHz, "minhz", options.MinHz, "Minimum whistle frequency in Hz")
	flag.Float64Var(&options.MaxHz, "maxhz", options.MaxHz, "Maximum whistle frequency in Hz")
	flag.Float64Var(&options.MinRally, "minrally", options.MinRally, "Minimum rally duration in seconds")
	flag.Float64Var(&options.MaxRally, "maxrally", options.MaxRally, "Maximum rally duration in seconds")
	flag.Float64Var(&options.ServeDelay, "serve-delay", options.ServeDelay, "Seconds from whistle to estimated serve (-1 estimates from motion)")
	flag.Float64Var(&options.MotionScale, "motion-scale", options.MotionScale, "Court motion threshold multiplier")
	debug := flag.Bool("debug", false, "Print detailed whistle + court motion diagnostics")

	flag.Parse()
	options.FastVideo = options.FastVideo && !*slowVideo
	if flag.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "expected exactly one input video path, got %d\n", flag.NArg())
		fmt.Fprintln(os.Stderr, "Usage: rally-detect [options] <match.mp4>")
		flag.PrintDefaults()
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	result, err := rallydetect.Detect(ctx, flag.Arg(0), options)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if *debug {
		if options.FastVideo {
			fmt.Printf("Sparse video scan used: %t\n", result.FastVideoUsed)
		}
		fmt.Printf("Court motion threshold: %.2f | Whistles found: %d\n", result.MotionThreshold, len(result.Whistles))
		for i, w := range result.Whistles {
			fmt.Printf("  W%03d: %s | dur=%.2fs | blasts=%d | postMotion=%.2f\n",
				i+1, formatTime(w.Start), w.Duration, w.BlastCount, w.PostMotion)
		}
		fmt.Println()
	}

	timeout, setBreak := 0, 0
	for _, b := range result.Breaks {
		switch b.Kind {
		case rallydetect.SetBreak:
			setBreak++
			fmt.Printf("=== Set Break %02d: %s --> %s (%.0fs) ===\n",
				setBreak, formatTime(b.Start), formatTime(b.End), b.End-b.Start)
		case rallydetect.Timeout:
			timeout++
			fmt.Printf("--- Timeout %02d:   %s --> %s (%.0fs, blasts=%d) ---\n",
				timeout, formatTime(b.Start), formatTime(b.End), b.End-b.Start, b.BlastCount)
		}
	}

	for idx, r := range result.Rallies {
		fmt.Printf("Rally %02d:  %s --> %s  (%.1fs)  [%s]\n",
			idx+1, formatTime(r.Start), formatTime(r.End), r.End-r.Start, r.Source)
	}
	fmt.Printf("\nSummary: %d rallies detected (%d timeouts, %d set breaks)\n",
		len(result.Rallies), timeout, setBreak)
}
