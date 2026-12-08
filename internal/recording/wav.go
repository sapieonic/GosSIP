package recording

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
)

// WAV format constants (ADR 0026).
const (
	// SampleRate is the recording sample rate in Hz.
	SampleRate = rtp.SampleRate
	// Channels is the number of channels: 0 trunk, 1 consumer.
	Channels = 2
	// BitsPerSample is the PCM sample width.
	BitsPerSample = 16
	// BlockAlign is the size of one stereo sample frame in bytes.
	BlockAlign = Channels * BitsPerSample / 8
	// ByteRate is the number of audio bytes per second (128 kbit/s).
	ByteRate = SampleRate * BlockAlign
	// HeaderSize is the size of the canonical RIFF/WAVE header written before the data.
	HeaderSize = 44
	// ContentType is the MIME type of uploaded recordings.
	ContentType = "audio/wav"

	// slotBytes is the size of one 20 ms stereo slot in the data chunk.
	slotBytes = rtp.FrameSamples * BlockAlign
	// maxDataSize is the largest data chunk a RIFF header can describe.
	maxDataSize = 1<<32 - 1 - (HeaderSize - 8)
)

// wavHeader returns the canonical 44-byte header for a stereo s16le 8 kHz file whose
// data chunk holds dataLen bytes.
func wavHeader(dataLen int64) [HeaderSize]byte {
	if dataLen > maxDataSize {
		dataLen = maxDataSize
	}
	var h [HeaderSize]byte
	le := binary.LittleEndian
	copy(h[0:4], "RIFF")
	le.PutUint32(h[4:8], uint32(dataLen+HeaderSize-8))
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	le.PutUint32(h[16:20], 16) // fmt chunk size
	le.PutUint16(h[20:22], 1)  // PCM
	le.PutUint16(h[22:24], Channels)
	le.PutUint32(h[24:28], SampleRate)
	le.PutUint32(h[28:32], ByteRate)
	le.PutUint16(h[32:34], BlockAlign)
	le.PutUint16(h[34:36], BitsPerSample)
	copy(h[36:40], "data")
	le.PutUint32(h[40:44], uint32(dataLen))
	return h
}

// durationOf returns the playing time of dataLen bytes of stereo PCM.
func durationOf(dataLen int64) time.Duration {
	return time.Duration(dataLen/BlockAlign) * time.Second / SampleRate
}

// WAV is a decoded stereo recording, for tests and tools.
type WAV struct {
	SampleRate int
	Channels   int
	// Trunk and Consumer hold the samples of channel 0 and channel 1.
	Trunk, Consumer []int16
}

// ErrNotWAV is returned by ParseWAV for input that is not a canonical stereo PCM WAV.
var ErrNotWAV = errors.New("recording: not a stereo 16-bit PCM WAV")

// ParseWAV reads a file written by a Recorder: a canonical 44-byte header, then
// interleaved stereo s16le samples. The header sizes must match the data.
func ParseWAV(r io.Reader) (WAV, error) {
	var h [HeaderSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return WAV{}, fmt.Errorf("%w: header: %w", ErrNotWAV, err)
	}
	le := binary.LittleEndian
	if string(h[0:4]) != "RIFF" || string(h[8:12]) != "WAVE" || string(h[12:16]) != "fmt " ||
		string(h[36:40]) != "data" || le.Uint32(h[16:20]) != 16 || le.Uint16(h[20:22]) != 1 ||
		le.Uint16(h[34:36]) != BitsPerSample || le.Uint16(h[22:24]) != Channels {
		return WAV{}, ErrNotWAV
	}
	dataLen := int64(le.Uint32(h[40:44]))
	if int64(le.Uint32(h[4:8])) != dataLen+HeaderSize-8 || dataLen%BlockAlign != 0 {
		return WAV{}, fmt.Errorf("%w: inconsistent sizes", ErrNotWAV)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return WAV{}, err
	}
	if int64(len(data)) != dataLen {
		return WAV{}, fmt.Errorf("%w: header says %d data bytes, file has %d", ErrNotWAV, dataLen, len(data))
	}
	n := len(data) / BlockAlign
	w := WAV{
		SampleRate: int(le.Uint32(h[24:28])), Channels: Channels,
		Trunk: make([]int16, n), Consumer: make([]int16, n),
	}
	for i := range n {
		w.Trunk[i] = int16(le.Uint16(data[i*BlockAlign:]))
		w.Consumer[i] = int16(le.Uint16(data[i*BlockAlign+2:]))
	}
	return w, nil
}
