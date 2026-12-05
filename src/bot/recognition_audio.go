package main

import (
	"bufio"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"sort"
)

const (
	recognitionSampleRate    = 16000
	recognitionWindowSeconds = 12
)

type recognitionSegment struct {
	path    string
	samples []int16
}

// prepareRecognitionSegments picks up to three different windows: the most energetic,
// the middle and the beginning. Invalid WAV data falls back to the original file; ffmpeg
// produced it already, so this path is primarily for bounded test doubles.
func prepareRecognitionSegments(path string) ([]recognitionSegment, func(), error) {
	samples, err := readRecognitionWAV(path)
	if err != nil {
		return []recognitionSegment{{path: path}}, func() {}, nil
	}
	windows := recognitionWindows(samples)
	segments := make([]recognitionSegment, 0, len(windows))
	created := make([]string, 0, len(windows))
	cleanup := func() {
		for _, name := range created {
			_ = os.Remove(name)
		}
	}
	for index, start := range windows {
		end := min(len(samples), start+recognitionWindowSeconds*recognitionSampleRate)
		window := samples[start:end]
		segmentPath := path
		if len(samples) > recognitionWindowSeconds*recognitionSampleRate {
			segmentPath = filepath.Join(filepath.Dir(path), "segment-"+string(rune('a'+index))+".wav")
			if err := writeRecognitionWAV(segmentPath, window); err != nil {
				cleanup()
				return nil, func() {}, errInvalidVoiceAudio
			}
			created = append(created, segmentPath)
		}
		segments = append(segments, recognitionSegment{path: segmentPath, samples: window})
	}
	return segments, cleanup, nil
}

func recognitionWindows(samples []int16) []int {
	window := recognitionWindowSeconds * recognitionSampleRate
	if len(samples) <= 15*recognitionSampleRate {
		return []int{0}
	}
	block := 2 * recognitionSampleRate
	bestBlock, bestEnergy := 0, -1.0
	for start := 0; start < len(samples); start += block {
		end := min(len(samples), start+block)
		energy := pcmRMS(samples[start:end])
		if energy > bestEnergy {
			bestBlock, bestEnergy = start, energy
		}
	}
	best := bestBlock + block/2 - window/2
	best = max(0, min(best, len(samples)-window))
	middle := (len(samples) - window) / 2
	windows := make([]int, 0, 3)
	for _, start := range []int{best, middle, 0} {
		duplicate := false
		for _, existing := range windows {
			if absInt(existing-start) < recognitionSampleRate {
				duplicate = true
				break
			}
		}
		if !duplicate {
			windows = append(windows, start)
		}
	}
	return windows
}

func pcmRMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, sample := range samples {
		value := float64(sample)
		sum += value * value
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// normalizeRecognitionSamples is a fallback for quiet recordings. It avoids boosting
// near-silence and never clips peaks; normal/loud recordings are left untouched.
func normalizeRecognitionSamples(samples []int16) ([]int16, bool) {
	rms := pcmRMS(samples)
	if rms < 50 || rms >= 2500 {
		return nil, false
	}
	gain := min(8.0, 3000/rms)
	peak := 0
	for _, sample := range samples {
		peak = max(peak, absInt(int(sample)))
	}
	if peak > 0 {
		gain = min(gain, 31000.0/float64(peak))
	}
	if gain < 1.15 {
		return nil, false
	}
	normalized := make([]int16, len(samples))
	for index, sample := range samples {
		value := int(math.Round(float64(sample) * gain))
		normalized[index] = int16(max(-32768, min(32767, value)))
	}
	return normalized, true
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func readRecognitionWAV(path string) ([]int16, error) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errInvalidVoiceAudio
	}
	formatOK := false
	for offset := 12; offset+8 <= len(data); {
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		start := offset + 8
		end := start + size
		if size < 0 || end < start || end > len(data) {
			return nil, errInvalidVoiceAudio
		}
		switch string(data[offset : offset+4]) {
		case "fmt ":
			if size < 16 || binary.LittleEndian.Uint16(data[start:start+2]) != 1 ||
				binary.LittleEndian.Uint16(data[start+2:start+4]) != 1 ||
				binary.LittleEndian.Uint32(data[start+4:start+8]) != recognitionSampleRate ||
				binary.LittleEndian.Uint16(data[start+14:start+16]) != 16 {
				return nil, errInvalidVoiceAudio
			}
			formatOK = true
		case "data":
			if !formatOK {
				return nil, errInvalidVoiceAudio
			}
			samples := make([]int16, size/2)
			for index := range samples {
				samples[index] = int16(binary.LittleEndian.Uint16(data[start+index*2 : start+index*2+2]))
			}
			return samples, nil
		}
		offset = end + size%2
	}
	return nil, errInvalidVoiceAudio
}

func writeRecognitionWAV(path string, samples []int16) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writer := bufio.NewWriterSize(file, 64*1024)
	dataSize := uint32(len(samples) * 2)
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], 36+dataSize)
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1)
	binary.LittleEndian.PutUint16(header[22:24], 1)
	binary.LittleEndian.PutUint32(header[24:28], recognitionSampleRate)
	binary.LittleEndian.PutUint32(header[28:32], recognitionSampleRate*2)
	binary.LittleEndian.PutUint16(header[32:34], 2)
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], dataSize)
	if _, err := writer.Write(header); err != nil {
		_ = file.Close()
		return err
	}
	buffer := make([]byte, 2)
	for _, sample := range samples {
		binary.LittleEndian.PutUint16(buffer, uint16(sample))
		if _, err := writer.Write(buffer); err != nil {
			_ = file.Close()
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func summarizeRecognitionResults(results []recognizedTrack) recognizedTrack {
	type group struct {
		track recognizedTrack
		votes int
		first int
	}
	groups := make(map[string]*group)
	for index, result := range results {
		key := normalizeSearchText(result.Artist) + "\x00" + normalizeSearchText(result.Title)
		current := groups[key]
		if current == nil {
			result.Alternatives = nil
			result.Uncertain = false
			current = &group{track: result, first: index}
			groups[key] = current
		}
		current.votes++
	}
	ordered := make([]*group, 0, len(groups))
	for _, current := range groups {
		ordered = append(ordered, current)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].votes != ordered[j].votes {
			return ordered[i].votes > ordered[j].votes
		}
		return ordered[i].first < ordered[j].first
	})
	if len(ordered) == 0 {
		return recognizedTrack{}
	}
	best := ordered[0].track
	best.Votes = ordered[0].votes
	best.Attempts = len(results)
	best.Uncertain = len(ordered) > 1 && ordered[0].votes == ordered[1].votes
	for _, current := range ordered[1:] {
		alternative := current.track
		alternative.Votes = current.votes
		alternative.Attempts = len(results)
		best.Alternatives = append(best.Alternatives, alternative)
	}
	return best
}
