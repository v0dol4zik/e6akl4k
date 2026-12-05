package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRecognitionWindowsUseEnergyMiddleAndBeginning(t *testing.T) {
	samples := make([]int16, 60*recognitionSampleRate)
	for index := 40 * recognitionSampleRate; index < 42*recognitionSampleRate; index++ {
		samples[index] = 5000
	}
	windows := recognitionWindows(samples)
	if len(windows) != 3 {
		t.Fatalf("windows=%v", windows)
	}
	if windows[0] != 35*recognitionSampleRate || windows[1] != 24*recognitionSampleRate || windows[2] != 0 {
		t.Fatalf("unexpected window order: %v", windows)
	}
}

func TestNormalizeRecognitionSamplesOnlyAsUsefulFallback(t *testing.T) {
	quiet := make([]int16, recognitionSampleRate)
	for index := range quiet {
		quiet[index] = 100
	}
	quiet[500] = 10000
	normalized, ok := normalizeRecognitionSamples(quiet)
	if !ok {
		t.Fatal("quiet recording was not normalized")
	}
	for _, sample := range normalized {
		if sample > 31000 || sample < -31000 {
			t.Fatalf("normalization clipped a peak: %d", sample)
		}
	}
	if normalized[0] != 310 {
		t.Fatalf("peak limit changed the whole window unexpectedly: %d", normalized[0])
	}
	if _, ok := normalizeRecognitionSamples(make([]int16, recognitionSampleRate)); ok {
		t.Fatal("silence must not be amplified")
	}
	loud := make([]int16, recognitionSampleRate)
	for index := range loud {
		loud[index] = 5000
	}
	if _, ok := normalizeRecognitionSamples(loud); ok {
		t.Fatal("an already loud recording must keep its raw form")
	}
}

func TestRecognitionWAVRoundTripAndSegmentCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.wav")
	samples := make([]int16, 20*recognitionSampleRate)
	for index := range samples {
		samples[index] = int16(index%1000 - 500)
	}
	for index := 14 * recognitionSampleRate; index < 16*recognitionSampleRate; index++ {
		samples[index] = 5000
	}
	if err := writeRecognitionWAV(path, samples); err != nil {
		t.Fatal(err)
	}
	decoded, err := readRecognitionWAV(path)
	if err != nil || !reflect.DeepEqual(decoded, samples) {
		t.Fatalf("WAV round trip failed: err=%v", err)
	}
	segments, cleanup, err := prepareRecognitionSegments(path)
	if err != nil || len(segments) != 3 {
		t.Fatalf("segments=%d err=%v", len(segments), err)
	}
	for _, segment := range segments {
		if len(segment.samples) != recognitionWindowSeconds*recognitionSampleRate {
			t.Fatalf("segment has %d samples", len(segment.samples))
		}
	}
	cleanup()
	for _, segment := range segments {
		if segment.path != path {
			if _, err := os.Stat(segment.path); !os.IsNotExist(err) {
				t.Fatalf("segment was not removed: %v", err)
			}
		}
	}
}

func TestSummarizeRecognitionResultsVotesAndFlagsTies(t *testing.T) {
	a := recognizedTrack{Title: "Song A", Artist: "Artist"}
	b := recognizedTrack{Title: "Song B", Artist: "Artist"}
	best := summarizeRecognitionResults([]recognizedTrack{a, b, a})
	if best.Title != a.Title || best.Votes != 2 || best.Attempts != 3 || best.Uncertain || len(best.Alternatives) != 1 {
		t.Fatalf("unexpected vote result: %#v", best)
	}
	tie := summarizeRecognitionResults([]recognizedTrack{a, b})
	if !tie.Uncertain || len(tie.Alternatives) != 1 || tie.Alternatives[0].Title != b.Title {
		t.Fatalf("tie was not marked uncertain: %#v", tie)
	}
}

func TestVersionMarkersRespectWordsAndRecognizedVersion(t *testing.T) {
	if hasVersionMarker("olive branches", "live") {
		t.Fatal("live matched inside olive")
	}
	if !hasVersionMarker("artist song live", "live") || !hasVersionMarker("artist song кавер", "кавер") {
		t.Fatal("real version markers were not found")
	}
	candidates := rankCandidates("Artist Song (Live)", 0, []inlineCandidate{{Title: "Song (Live)", Artist: "Artist"}})
	if len(candidates) != 1 || candidates[0].Match == "variant" {
		t.Fatal("a version explicitly present in the Shazam title was penalized")
	}
}
