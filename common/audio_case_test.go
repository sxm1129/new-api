package common

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// minimalWAV builds a valid 16-bit PCM mono WAV with the given number of sample frames.
func minimalWAV(sampleRate uint32, frames int) []byte {
	const numChannels = 1
	const bitsPerSample = 16
	dataSize := frames * numChannels * (bitsPerSample / 8)
	buf := &bytes.Buffer{}
	buf.WriteString("RIFF")
	binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	binary.Write(buf, binary.LittleEndian, uint32(16))
	binary.Write(buf, binary.LittleEndian, uint16(1)) // PCM
	binary.Write(buf, binary.LittleEndian, uint16(numChannels))
	binary.Write(buf, binary.LittleEndian, sampleRate)
	byteRate := sampleRate * numChannels * (bitsPerSample / 8)
	binary.Write(buf, binary.LittleEndian, byteRate)
	binary.Write(buf, binary.LittleEndian, uint16(numChannels*(bitsPerSample/8)))
	binary.Write(buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

func TestGetAudioDurationCaseInsensitiveExt(t *testing.T) {
	wav := minimalWAV(8000, 8000) // 1 second

	for _, ext := range []string{".wav", ".WAV", ".Wav"} {
		d, err := GetAudioDuration(context.Background(), bytes.NewReader(wav), ext)
		if err != nil {
			t.Fatalf("ext %q: unexpected error: %v", ext, err)
		}
		if d < 0.99 || d > 1.01 {
			t.Fatalf("ext %q: expected ~1s duration, got %v", ext, d)
		}
	}
}

func TestGetAudioDurationUppercaseNotUnsupported(t *testing.T) {
	_, err := GetAudioDuration(context.Background(), bytes.NewReader([]byte("not audio")), ".MP3")
	if err != nil && strings.Contains(err.Error(), "unsupported audio format") {
		t.Fatalf("uppercase extension rejected as unsupported: %v", err)
	}
}

func TestGetWAVDurationStreamingHeaderClampsToActualSize(t *testing.T) {
	// 24kHz 16-bit mono PCM: 48,000 bytes/sec; 94,080 frames = 3.92s (matches DashScope TTS WAV)
	const sampleRate = 24000
	const frames = 94080
	const expectedSec = 3.92

	base := minimalWAV(sampleRate, frames)

	cases := []struct {
		name     string
		build    func() []byte
		expected float64
	}{
		{
			name: "standard wav exact data size",
			build: func() []byte {
				return append([]byte(nil), base...)
			},
			expected: expectedSec,
		},
		{
			name: "normal wav with trailing metadata chunk preserves declared data size",
			build: func() []byte {
				out := append([]byte(nil), base...)
				// Append a 200-byte LIST metadata chunk after data chunk
				out = append(out, []byte("LIST")...)
				out = binary.LittleEndian.AppendUint32(out, 192)
				out = append(out, make([]byte, 192)...)
				binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
				return out
			},
			expected: expectedSec,
		},
		{
			name: "dashscope streaming wav sentinel 0x7FFFFF9B",
			build: func() []byte {
				out := append([]byte(nil), base...)
				binary.LittleEndian.PutUint32(out[4:8], 0x7FFFFFBF)
				binary.LittleEndian.PutUint32(out[40:44], 0x7FFFFF9B)
				return out
			},
			expected: expectedSec,
		},
		{
			name: "ffmpeg pipe streaming wav sentinel 0xFFFFFFFF",
			build: func() []byte {
				out := append([]byte(nil), base...)
				binary.LittleEndian.PutUint32(out[4:8], 0xFFFFFFFF)
				binary.LittleEndian.PutUint32(out[40:44], 0xFFFFFFFF)
				return out
			},
			expected: expectedSec,
		},
		{
			name: "zero declared data size falls back to remaining stream length",
			build: func() []byte {
				out := append([]byte(nil), base...)
				binary.LittleEndian.PutUint32(out[40:44], 0)
				return out
			},
			expected: expectedSec,
		},
		{
			name: "header-only streaming wav clamps to zero",
			build: func() []byte {
				out := append([]byte(nil), base[:44]...)
				binary.LittleEndian.PutUint32(out[4:8], 0x7FFFFFBF)
				binary.LittleEndian.PutUint32(out[40:44], 0x7FFFFF9B)
				return out
			},
			expected: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := GetAudioDuration(context.Background(), bytes.NewReader(tc.build()), ".wav")
			require.NoError(t, err)
			assert.InDelta(t, tc.expected, d, 0.005)
		})
	}
}

// An mp3 that ends inside a frame is measured by its complete frames; one with no complete frame is still rejected.
func TestGetAudioDurationMP3TruncatedTail(t *testing.T) {
	const bitRate, sampleRate, samplesPerFrame = 128000, 44100, 1152
	mpeg1Layer3Header := []byte{0xFF, 0xFB, 0x90, 0x00}
	frame := make([]byte, samplesPerFrame/8*bitRate/sampleRate)
	copy(frame, mpeg1Layer3Header)
	partial := len(frame) / 4

	d, err := GetAudioDuration(context.Background(), bytes.NewReader(bytes.Repeat(frame, 11)[:10*len(frame)+partial]), ".mp3")
	require.NoError(t, err)
	assert.InDelta(t, 10.0*samplesPerFrame/sampleRate, d, 0.001)

	_, err = GetAudioDuration(context.Background(), bytes.NewReader(frame[:partial]), ".mp3")
	require.Error(t, err)
}
