package rallydetect

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestScanWhistlesWithFragmentedReads(t *testing.T) {
	t.Parallel()

	const samples = sampleRate*7/5 + 73
	pcm := make([]byte, samples*2)
	for i := range samples {
		if i >= sampleRate/5 && i < sampleRate*3/5 || i >= sampleRate {
			sample := int16(16000 * math.Sin(2*math.Pi*4000*float64(i)/sampleRate))
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
		}
	}

	reader := iotest.OneByteReader(bytes.NewReader(pcm))
	whistles, duration, err := scanWhistles(t.Context(), reader, presets["medium"], 2400, 4400, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := float64(samples) / sampleRate; duration != want {
		t.Fatalf("audio duration = %v, want %v", duration, want)
	}
	if len(whistles) != 1 || whistles[0].BlastCount != 2 {
		t.Fatalf("whistles = %+v, want one whistle with two blasts", whistles)
	}
	const tolerance = 0.04 + 1e-9 // Two hops plus rounding slack for the exported seconds.
	if w := whistles[0]; math.Abs(w.Start-0.2) > tolerance || math.Abs(w.Start+w.Duration-1.4) > tolerance {
		t.Fatalf("whistle = %+v, want interval near 0.2 to 1.4 seconds", w)
	}
}

func TestScanWhistlesMinimumDurationIsIndependentOfOffset(t *testing.T) {
	t.Parallel()

	const burstSamples = 225 * sampleRate / 1000
	for _, offset := range []int{sampleRate / 2, sampleRate, 2 * sampleRate, 3 * sampleRate, 4 * sampleRate} {
		pcm := make([]byte, 2*(offset+burstSamples+sampleRate/5))
		for i := range burstSamples {
			sample := int16(18000 * math.Cos(2*math.Pi*4000*float64(i)/sampleRate))
			binary.LittleEndian.PutUint16(pcm[2*(offset+i):], uint16(sample))
		}
		whistles, _, err := scanWhistles(t.Context(), bytes.NewReader(pcm), presets["medium"], 2400, 4400, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(whistles) != 1 || whistles[0].Duration != 0.24 {
			t.Fatalf("whistles at %.2fs = %+v, want one lasting 0.24s", float64(offset)/sampleRate, whistles)
		}
	}
}

func TestScanWhistlesDetectsEdgeFrequencyBands(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		hz    float64
		minHz float64
		maxHz float64
	}{
		{name: "below background band", hz: 250, minHz: 200, maxHz: 300},
		{name: "Nyquist", hz: sampleRate / 2, minHz: 7990, maxHz: 8000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := make([]byte, sampleRate*2)
			for i := range sampleRate {
				sample := int16(18000 * math.Cos(2*math.Pi*tc.hz*float64(i)/sampleRate))
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
			}
			whistles, _, err := scanWhistles(t.Context(), bytes.NewReader(pcm), presets["medium"], tc.minHz, tc.maxHz, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(whistles) != 1 {
				t.Fatalf("whistles for %g Hz = %+v, want one", tc.hz, whistles)
			}
		})
	}
}

func TestScanWhistlesRejectsPartialSample(t *testing.T) {
	t.Parallel()

	_, _, err := scanWhistles(t.Context(), bytes.NewReader(make([]byte, winSize*2+1)), presets["medium"], 2400, 4400, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want %v", err, io.ErrUnexpectedEOF)
	}
}

func TestScanWhistlesCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := scanWhistles(ctx, iotest.ErrReader(io.ErrNoProgress), presets["medium"], 2400, 4400, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want %v", err, context.Canceled)
	}
}

func TestCourtMotionRegion(t *testing.T) {
	t.Parallel()

	corners := []Point{{X: 0.1, Y: 0.2}, {X: 0.8, Y: 0.2}, {X: 0.9, Y: 0.8}, {X: 0.2, Y: 0.8}}
	region, err := courtMotionRegion("unused", corners)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(corners)
	reversed, err := courtMotionRegion("unused", corners)
	if err != nil {
		t.Fatal(err)
	}
	if region.crop == "unused" || len(region.farPixels) == 0 || len(region.farPixels) >= len(region.pixels) {
		t.Fatal("expected a court crop with a nonempty far-court subset")
	}
	if reversed.crop != region.crop || !slices.Equal(reversed.pixels, region.pixels) || !slices.Equal(reversed.farPixels, region.farPixels) {
		t.Fatal("reversing corner order changed the court region")
	}

	corners[1], corners[2] = corners[2], corners[1]
	if _, err := courtMotionRegion("unused", corners); err == nil {
		t.Fatal("expected an error for crossing court edges")
	}
}

func TestHasDenseKeyframes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		log  string
		want bool
	}{
		{name: "dense", log: "pts_time:0.1\npts_time:1\npts_time:2.5", want: true},
		{name: "sparse", log: "pts_time:0\npts_time:1.6"},
		{name: "duplicate", log: "pts_time:1\npts_time:1"},
		{name: "malformed", log: "pts_time:0\npts_time:N/A"},
		{name: "one frame", log: "pts_time:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasDenseKeyframes(tc.log); got != tc.want {
				t.Fatalf("hasDenseKeyframes(%q) = %t, want %t", tc.log, got, tc.want)
			}
		})
	}
}

func TestBreaksFromWhistles(t *testing.T) {
	t.Parallel()

	whistles := []Whistle{{Start: 2, BlastCount: 2}, {Start: 34}, {Start: 144}}
	motion := make([]float64, 155*videoFPS)
	for _, start := range []int{35, 145} {
		for i := start * videoFPS; i < (start+5)*videoFPS; i++ {
			motion[i] = 2
		}
	}
	want := []Break{
		{Kind: Timeout, Start: 2, End: 34, BlastCount: 2},
		{Kind: SetBreak, Start: 34, End: 144},
	}
	for _, tc := range []struct {
		name    string
		rallies []Rally
		want    []Break
	}{
		{name: "no rallies", want: want},
		{name: "rally already in progress", rallies: []Rally{{Start: 1, End: 5}}, want: want[1:]},
		{name: "rally inside timeout", rallies: []Rally{{Start: 7, End: 12}}, want: want[1:]},
		{name: "rally ends at timeout start", rallies: []Rally{{Start: 0, End: 2}}, want: want},
		{name: "rally starts at timeout end", rallies: []Rally{{Start: 34, End: 39}}, want: want[:1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := breaksFromWhistles(whistles, tc.rallies, motion, 1, 0)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("breaks = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestBreaksFromWhistlesGapBoundaries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		start, end float64
		want       BreakKind
	}{
		{name: "below timeout minimum", start: 4.12, end: 32.10},
		{name: "at timeout minimum", start: 4.12, end: 32.12, want: Timeout},
		{name: "at timeout maximum", start: 33.08, end: 128.08, want: Timeout},
		{name: "above timeout maximum", start: 33.08, end: 128.10},
		{name: "at set-break threshold", start: 28.02, end: 128.02},
		{name: "above set-break threshold", start: 28.02, end: 128.04, want: SetBreak},
	} {
		t.Run(tc.name, func(t *testing.T) {
			motion := make([]float64, int(tc.end+7)*videoFPS)
			for i := int(math.Ceil((tc.end + 1) * videoFPS)); i < len(motion); i++ {
				motion[i] = 2
			}
			whistles := []Whistle{{Start: tc.start, BlastCount: 2}, {Start: tc.end}}
			got := breaksFromWhistles(whistles, nil, motion, 1, 0)
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("breaks = %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || got[0].Kind != tc.want {
				t.Fatalf("breaks = %+v, want one %s", got, tc.want)
			}
		})
	}
}

func TestDetectRejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*Options)
	}{
		{name: "sensitivity", change: func(o *Options) { o.Sensitivity = "unknown" }},
		{name: "whistle frequencies", change: func(o *Options) { o.MaxHz = o.MinHz }},
		{name: "whistle band", change: func(o *Options) { o.MinHz, o.MaxHz = 0, 10 }},
		{name: "rally durations", change: func(o *Options) { o.MaxRally = math.Inf(1) }},
		{name: "serve delay", change: func(o *Options) { o.ServeDelay = -2 }},
		{name: "motion scale", change: func(o *Options) { o.MotionScale = math.NaN() }},
		{name: "court", change: func(o *Options) { o.Court = []Point{{X: 0.5, Y: 0.5}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			tc.change(&opts)
			_, err := Detect(t.Context(), "unused.mp4", opts)
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("Detect error = %v, want error about %s", err, tc.name)
			}
		})
	}
}

func TestRallyMinimumDurationAtDifferentOffsets(t *testing.T) {
	t.Parallel()

	opts := DefaultOptions()
	opts.MinRally, opts.MaxRally = 3.5, 3.5
	opts.ServeDelay = 0

	for _, tc := range []struct {
		name       string
		start      float64
		frameCount int
		want       int
	}{
		{name: "aligned start", start: 0.50, frameCount: 16, want: 1},
		{name: "shifted start", start: 0.52, frameCount: 16, want: 1},
		{name: "video ends too soon", start: 0.52, frameCount: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			motion := make([]float64, tc.frameCount)
			for i := range motion {
				motion[i] = 2
			}
			rallies := ralliesFromServeWhistles([]Whistle{{Start: tc.start}}, motion, nil, 1, opts)
			if len(rallies) != tc.want {
				t.Fatalf("rallies = %+v, want %d", rallies, tc.want)
			}
			if len(rallies) == 1 && rallies[0].End != tc.start+opts.MaxRally {
				t.Fatalf("rally = %+v, want an end at %v", rallies[0], tc.start+opts.MaxRally)
			}
		})
	}
}

func TestSummarizeDetectionRecoversFastRally(t *testing.T) {
	t.Parallel()

	opts := DefaultOptions()
	opts.ServeDelay = 0
	diffs := make([]float64, 64)
	for i := range diffs {
		diffs[i] = 1
		if i >= 10 && i < 14 || i >= 26 && i < 32 {
			diffs[i] = 9
		}
	}
	whistles := []Whistle{{Start: 2}, {Start: 12}}
	scan := motionScan{diffs: diffs}
	base := summarizeDetection(slices.Clone(whistles), scan, false, opts)
	fast := summarizeDetection(whistles, scan, true, opts)
	if len(base.Rallies) != 1 || len(fast.Rallies) != 2 {
		t.Fatalf("base rallies = %+v, fast rallies = %+v, want one and two", base.Rallies, fast.Rallies)
	}
	if got := fast.Rallies[0]; got.Start != 2 || got.End != 7 {
		t.Fatalf("recovered rally = %+v, want 2 to 7 seconds", got)
	}
	if fast.Rallies[1] != base.Rallies[0] {
		t.Fatalf("original rally changed from %+v to %+v", base.Rallies[0], fast.Rallies[1])
	}
}

func TestCourtRegroupKeepsNextRally(t *testing.T) {
	t.Parallel()

	opts := DefaultOptions()
	opts.ServeDelay = 2
	scan := motionScan{diffs: make([]float64, 100*videoFPS), regroupEnds: []float64{7}}
	for i := 2 * videoFPS; i < 17*videoFPS; i++ {
		scan.diffs[i] = 9
	}

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "full"},
		{name: "fast", fast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whistles := []Whistle{{Start: 0}, {Start: 6}, {Start: 8}}
			result := summarizeDetection(whistles, scan, tc.fast, opts)
			rallies := result.Rallies
			if len(rallies) != 2 || rallies[0].Start != 2 || rallies[0].End != 7 || rallies[1].Start != 10 {
				t.Fatalf("rallies = %+v, want a rally from 2s to 7s and another starting at 10s", rallies)
			}
		})
	}
}

func TestProgressReport(t *testing.T) {
	t.Parallel()

	var updates []Progress
	report := progressReport{
		duration: 100,
		callback: func(p Progress) { updates = append(updates, p) },
	}
	report.phase(ProgressScanning)
	report.advance(progressAudio, 100)
	report.last = time.Time{}
	report.advance(progressVideo, 100)
	report.phase(ProgressFallback)
	report.last = time.Time{}
	report.advance(progressVideo, 20)
	report.last = time.Time{}
	report.advance(progressVideo, 75)
	report.phase(ProgressFinalizing)
	report.phase(ProgressComplete)

	want := []Progress{
		{Percent: 0, Phase: ProgressScanning, PhasePercent: 0},
		{Percent: 99, Phase: ProgressScanning, PhasePercent: 99},
		{Percent: 99, Phase: ProgressFallback, PhasePercent: 0},
		{Percent: 99, Phase: ProgressFallback, PhasePercent: 20},
		{Percent: 99, Phase: ProgressFallback, PhasePercent: 75},
		{Percent: 99, Phase: ProgressFinalizing, PhasePercent: -1},
		{Percent: 100, Phase: ProgressComplete, PhasePercent: 100},
	}
	if !slices.Equal(updates, want) {
		t.Fatalf("progress = %+v, want %+v", updates, want)
	}
}

func TestOptionsEncodingOmitsProgressCallback(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		marshal func(any) ([]byte, error)
	}{
		{name: "JSON", marshal: json.Marshal},
		{name: "XML", marshal: xml.Marshal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			want, err := tc.marshal(opts)
			if err != nil {
				t.Fatal(err)
			}
			opts.OnProgress = func(Progress) {}
			got, err := tc.marshal(opts)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("encoded options = %s, want %s", got, want)
			}
		})
	}
}

func TestFastRallyRecoveryUsesEachWhistleOnce(t *testing.T) {
	t.Parallel()

	diffs := make([]float64, 80)
	for i, diff := range []float64{0, 0, 9, 4, 7, 4, 2, 0, 2, 7, 1, 5, 4, 9, 9, 6} {
		diffs[2*i], diffs[2*i+1] = diff, diff
	}
	result := summarizeDetection([]Whistle{{Start: 0}}, motionScan{diffs: diffs}, true, DefaultOptions())
	if len(result.Rallies) != 1 || result.Rallies[0].Start != 3 || result.Rallies[0].End != 6.5 {
		t.Fatalf("rallies = %+v, want only the original interval from 3 to 6.5 seconds", result.Rallies)
	}
}
