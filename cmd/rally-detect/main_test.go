package main

import (
	"slices"
	"testing"

	"github.com/tony2001/rally-detect"
)

func TestFormatTime(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		seconds float64
		want    string
	}{
		{name: "negative", seconds: -1, want: "00:00.00"},
		{name: "fraction", seconds: 72.344, want: "01:12.34"},
		{name: "minute rollover", seconds: 59.999, want: "01:00.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatTime(tc.seconds); got != tc.want {
				t.Fatalf("formatTime(%v) = %q, want %q", tc.seconds, got, tc.want)
			}
		})
	}
}

func TestParseCourt(t *testing.T) {
	t.Parallel()

	court, err := parseCourt(" 0.1, 0.2 :0.8,0.2:0.9,0.8:0.2,0.8 ")
	want := []rallydetect.Point{{X: 0.1, Y: 0.2}, {X: 0.8, Y: 0.2}, {X: 0.9, Y: 0.8}, {X: 0.2, Y: 0.8}}
	if err != nil || !slices.Equal(court, want) {
		t.Fatalf("parseCourt returned %+v, %v, want %+v and no error", court, err, want)
	}
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "missing corner", value: "0,0:1,0:1,1"},
		{name: "invalid coordinate", value: "0,0:1,0:1,1:x,1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseCourt(tc.value); err == nil {
				t.Fatalf("parseCourt(%q) succeeded, want an error", tc.value)
			}
		})
	}
}
