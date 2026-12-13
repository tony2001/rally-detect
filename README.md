# rally-detect

`rally-detect` estimates volleyball rally boundaries, timeouts, and set breaks from match footage. It combines referee whistles in the audio with motion on the court. Times are approximate and measured in seconds from the start of the input.

## Requirements

- Go 1.25.11 or later to build the CLI or use the package.
- `ffmpeg` on `PATH` and a video with an audio track.
- `ffprobe` on `PATH` for duration-based progress and more reliable fast-scan coverage checks. When duration metadata is unavailable, progress can be indeterminate and the detector can use audio duration to check coverage.

## Run the CLI

From the repository root, install the binary with `go install ./cmd/rally-detect`. Run it directly on the original match video.

```sh
rally-detect match.mp4
rally-detect -debug match.mp4
rally-detect -slow-video match.mp4
rally-detect -h
```

By default, the detector first tries a sparse scan of independently decodable H.264 frames. It automatically switches to the full scan if the sparse scan fails or has insufficient coverage. Use `-slow-video` to start with the full scan. Use `-debug` to see the detected whistles, motion threshold, and whether the sparse scan was used.

### Supply a court outline

Give four corners of a convex quadrilateral in perimeter order. Each coordinate is relative to the original frame and ranges from 0 to 1. The origin is the upper-left corner. Replace these example coordinates with the court corners in your footage.

```sh
rally-detect -court '0.30,0.28:0.70,0.28:0.88,0.82:0.12,0.82' match.mp4
```

In Go, set `Options.Court` to four `rallydetect.Point` values. A court outline takes precedence over `Options.Crop` and the CLI's `-crop` flag.

## Use the Go package

```sh
go get github.com/tony2001/rally-detect
```

Start with `DefaultOptions`. Pass a cancelable context to `Detect` when you need to stop a run. Set `OnProgress` to receive serialized progress updates. The callback can run on a worker goroutine and should return promptly. `Percent` tracks overall progress and `PhasePercent` tracks the current phase. A value of `-1` means the estimate is unknown.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/tony2001/rally-detect"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: detect match.mp4")
	}

	opts := rallydetect.DefaultOptions()
	opts.OnProgress = func(p rallydetect.Progress) {
		if p.Percent < 0 {
			log.Print(p.Phase)
			return
		}
		log.Printf("%s, %d%% complete", p.Phase, p.Percent)
	}

	result, err := rallydetect.Detect(context.Background(), os.Args[1], opts)
	if err != nil {
		log.Fatal(err)
	}
	for _, rally := range result.Rallies {
		fmt.Printf("%.2f to %.2f seconds\n", rally.Start, rally.End)
	}
}
```

`Result.Breaks` contains estimated timeouts and set breaks. `Result.Whistles`, `Result.MotionThreshold`, and `Result.FastVideoUsed` provide detection diagnostics. Run `go doc -all .` from the repository root for the full API.
