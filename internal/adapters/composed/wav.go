package composed

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// writeWAV writes pcm (mono s16le at rate) as a canonical 44-byte
// header PCM WAV file, the format whisper.cpp reads.
func writeWAV(w io.Writer, pcm []byte, rate int) error {
	hdr := make([]byte, 44)
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(36+len(pcm)))
	copy(hdr[8:], "WAVE")
	copy(hdr[12:], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:], 1) // mono
	binary.LittleEndian.PutUint32(hdr[24:], uint32(rate))
	binary.LittleEndian.PutUint32(hdr[28:], uint32(rate*bytesPerSample))
	binary.LittleEndian.PutUint16(hdr[32:], bytesPerSample)
	binary.LittleEndian.PutUint16(hdr[34:], 16)
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], uint32(len(pcm)))
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(pcm)
	return err
}

// readWAV extracts mono s16le PCM and its sample rate from a PCM WAV
// file. It walks the chunk list rather than assuming a 44-byte header,
// because macOS say inserts an FLLR padding chunk before "data".
// Multi-channel audio is downmixed to the first channel.
func readWAV(b []byte) (pcm []byte, rate int, err error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, 0, errors.New("wav: not a RIFF/WAVE file")
	}
	var channels, bits int
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4:]))
		body := b[off+8 : min(off+8+size, len(b))]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, 0, errors.New("wav: short fmt chunk")
			}
			if format := binary.LittleEndian.Uint16(body[0:]); format != 1 {
				return nil, 0, fmt.Errorf("wav: unsupported format %d (want PCM)", format)
			}
			channels = int(binary.LittleEndian.Uint16(body[2:]))
			rate = int(binary.LittleEndian.Uint32(body[4:]))
			bits = int(binary.LittleEndian.Uint16(body[14:]))
		case "data":
			if rate == 0 {
				return nil, 0, errors.New("wav: data chunk before fmt chunk")
			}
			if bits != 16 {
				return nil, 0, fmt.Errorf("wav: unsupported %d-bit samples (want 16)", bits)
			}
			if channels <= 1 {
				return body, rate, nil
			}
			frame := channels * bytesPerSample
			mono := make([]byte, 0, len(body)/channels)
			for i := 0; i+frame <= len(body); i += frame {
				mono = append(mono, body[i], body[i+1])
			}
			return mono, rate, nil
		}
		// Chunks are word-aligned.
		off += 8 + size + size%2
	}
	return nil, 0, errors.New("wav: no data chunk")
}

// resample converts mono s16le PCM from one rate to another by linear
// interpolation. Plenty for speech going to a speaker.
func resample(pcm []byte, from, to int) []byte {
	if from == to || from <= 0 || to <= 0 {
		return pcm
	}
	n := len(pcm) / bytesPerSample
	if n == 0 {
		return nil
	}
	sample := func(i int) float64 {
		return float64(int16(binary.LittleEndian.Uint16(pcm[i*bytesPerSample:])))
	}
	outN := int(int64(n) * int64(to) / int64(from))
	out := make([]byte, outN*bytesPerSample)
	for j := range outN {
		pos := float64(j) * float64(from) / float64(to)
		i := int(pos)
		frac := pos - float64(i)
		v := sample(i)
		if i+1 < n {
			v += (sample(i+1) - v) * frac
		}
		binary.LittleEndian.PutUint16(out[j*bytesPerSample:], uint16(int16(v)))
	}
	return out
}
