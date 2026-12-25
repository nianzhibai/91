// Package mediasig computes compact perceptual signatures of video content and
// decides whether two signatures show the same video.
//
// A signature is a list of frames sampled from a few windows of the source.
// Every frame keeps its own source timestamp, so comparison never depends on
// how the frames were obtained: frames decoded from the source, from locally
// copied clips or from an existing teaser are all compared in source time.
package mediasig

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// Window is a span of source time.
type Window struct {
	Start    time.Duration
	Duration time.Duration
}

// Frame is one sampled source frame.
type Frame struct {
	// At is the frame's source timestamp.
	At time.Duration
	// Window indexes the sampled window the frame belongs to.
	Window int
	// Hash is the 64-bit perceptual hash of the frame's content region.
	Hash uint64
	// Informative frames carry enough detail to be compared. Black, flat and
	// mostly letterboxed frames match each other regardless of content.
	Informative bool
}

// Signature is the perceptual signature of one video.
type Signature struct {
	// Duration is the source duration. Comparison maps timestamps between
	// two videos proportionally to their durations.
	Duration time.Duration
	// Frames are ordered by At.
	Frames []Frame
}

// InformativeFrames returns the number of frames that take part in comparison.
func (s *Signature) InformativeFrames() int {
	if s == nil {
		return 0
	}
	n := 0
	for _, frame := range s.Frames {
		if frame.Informative {
			n++
		}
	}
	return n
}

// SampledWindows returns the number of windows that contributed frames.
func (s *Signature) SampledWindows() int {
	if s == nil {
		return 0
	}
	var mask uint64
	var extra map[int]struct{}
	for _, frame := range s.Frames {
		if uint(frame.Window) < 64 {
			mask |= 1 << uint(frame.Window)
		} else {
			if extra == nil {
				extra = make(map[int]struct{})
			}
			extra[frame.Window] = struct{}{}
		}
	}
	n := len(extra)
	for mask != 0 {
		mask &= mask - 1
		n++
	}
	return n
}

// SignatureFormat is the first byte of every encoded signature. It versions
// the encoding and the sampling: format 3 samples the decoded source picture
// at the fixed fractions of preview.longVideoSegmentFractions. Bump it when
// the sampling or hashing changes so that stored signatures of the old scheme
// are renewed instead of compared against incompatible ones.
const SignatureFormat = 3

// MarshalBinary encodes the signature compactly for storage: about 13 bytes
// per frame.
func (s *Signature) MarshalBinary() ([]byte, error) {
	out := make([]byte, 0, 8+len(s.Frames)*14)
	out = append(out, SignatureFormat)
	out = binary.AppendUvarint(out, uint64(s.Duration/time.Millisecond))
	out = binary.AppendUvarint(out, uint64(len(s.Frames)))
	for _, frame := range s.Frames {
		if frame.At < 0 || frame.Window < 0 {
			return nil, errors.New("mediasig: negative frame position")
		}
		out = binary.AppendUvarint(out, uint64(frame.At/time.Millisecond))
		out = binary.AppendUvarint(out, uint64(frame.Window))
		informative := byte(0)
		if frame.Informative {
			informative = 1
		}
		out = append(out, informative)
		out = binary.LittleEndian.AppendUint64(out, frame.Hash)
	}
	return out, nil
}

var errVarintOverflow = errors.New("binary: varint overflows a 64-bit integer")

func uvarintDecodeErr(n, remLen int) error {
	if n < 0 {
		return errVarintOverflow
	}
	if remLen == 0 {
		return io.EOF
	}
	return io.ErrUnexpectedEOF
}

// UnmarshalBinary decodes a signature written by MarshalBinary. Data of
// another format version is an error.
func (s *Signature) UnmarshalBinary(data []byte) error {
	if len(data) == 0 || data[0] != SignatureFormat {
		return errors.New("mediasig: unsupported signature format")
	}
	rem := data[1:]
	durationMS, n := binary.Uvarint(rem)
	if n <= 0 {
		return fmt.Errorf("mediasig: decode duration: %w", uvarintDecodeErr(n, len(rem)))
	}
	rem = rem[n:]
	count, n := binary.Uvarint(rem)
	if n <= 0 {
		return errors.New("mediasig: decode frame count")
	}
	rem = rem[n:]
	if count > uint64(len(rem)) {
		return errors.New("mediasig: decode frame count")
	}
	initCap := count
	if maxFrames := uint64(len(rem) / 11); initCap > maxFrames {
		initCap = maxFrames
	}
	decoded := Signature{
		Duration: time.Duration(durationMS) * time.Millisecond,
		Frames:   make([]Frame, 0, initCap),
	}
	for i := uint64(0); i < count; i++ {
		atMS, n := binary.Uvarint(rem)
		if n <= 0 {
			return fmt.Errorf("mediasig: decode frame %d: %w", i, uvarintDecodeErr(n, len(rem)))
		}
		rem = rem[n:]
		window, n := binary.Uvarint(rem)
		if n <= 0 {
			return fmt.Errorf("mediasig: decode frame %d: %w", i, uvarintDecodeErr(n, len(rem)))
		}
		rem = rem[n:]
		if len(rem) < 9 {
			return fmt.Errorf("mediasig: decode frame %d: %w", i, io.ErrUnexpectedEOF)
		}
		decoded.Frames = append(decoded.Frames, Frame{
			At:          time.Duration(atMS) * time.Millisecond,
			Window:      int(window),
			Informative: rem[0] == 1,
			Hash:        binary.LittleEndian.Uint64(rem[1:9]),
		})
		rem = rem[9:]
	}
	if len(rem) != 0 {
		return errors.New("mediasig: trailing signature bytes")
	}
	*s = decoded
	return nil
}
