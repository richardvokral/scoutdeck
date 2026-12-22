package agent

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"github.com/gmkbenjamin/scoutdeck/internal/proc"
)

// Commands on the firmware's /speaker_cmd topic.
const (
	SpeakerStart int32 = 0
	SpeakerStop  int32 = 1
)

const (
	aacSampleRate = 16000
	aacFrameTime  = 1024 * time.Second / aacSampleRate // 64 ms per AAC frame
	// The firmware ignores larger frames and queues at most five, dropping the
	// oldest, so audio has to arrive in real time with a small head start.
	aacFrameMax  = 1024
	aacLeadTime  = 4 * aacFrameTime
	speakerDrain = 600 * time.Millisecond // robot-side audio buffer
	// The firmware's speaker node blocks for a second in every command. Audio
	// sent meanwhile would arrive as one burst and overflow its queue.
	speakerSettle = 1200 * time.Millisecond
)

// ROSSpeaker plays through the firmware's own speaker node, which decodes AAC
// frames published on /net_audio_frame. It needs no SSH.
type ROSSpeaker struct {
	Command func(context.Context, int32) error  // publishes on /speaker_cmd
	Frame   func(context.Context, []byte) error // publishes one ADTS frame on /net_audio_frame

	encode    func(context.Context, []byte) ([]byte, error) // tests; nil uses ffmpeg
	settle    time.Duration                                 // tests; 0 uses speakerSettle
	mu        sync.Mutex
	stoppedAt time.Time
}

// Play streams a WAV (see PCM16Mono) and returns when the robot has played it.
func (s *ROSSpeaker) Play(parent context.Context, wav []byte) error {
	pcm, err := PCM16Mono(wav)
	if err != nil {
		return err
	}
	if !s.mu.TryLock() {
		return fmt.Errorf("speaker is busy")
	}
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	encode, settle := s.encode, s.settle
	if encode == nil {
		encode = encodeAAC
	}
	if settle == 0 {
		settle = speakerSettle
	}
	aac, err := encode(ctx, pcm)
	if err != nil {
		return err
	}
	frames, err := splitADTS(aac)
	if err != nil {
		return err
	}
	// The node may still be blocked in the previous stop.
	if err := sleepUntil(ctx, s.stoppedAt.Add(settle)); err != nil {
		return err
	}
	if err := s.Command(ctx, SpeakerStart); err != nil {
		return fmt.Errorf("speaker start failed: %w", err)
	}
	err = s.stream(ctx, frames, time.Now().Add(settle))
	// Always release the robot's audio device, also after an error or when the
	// caller went away; stopping drops whatever is still queued.
	stop, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancelStop()
	stopErr := s.Command(stop, SpeakerStop)
	s.stoppedAt = time.Now()
	if err != nil {
		return fmt.Errorf("speaker playback failed: %w", err)
	}
	if stopErr != nil {
		return fmt.Errorf("speaker stop failed: %w", stopErr)
	}
	return nil
}

// stream paces frames against one clock so delays do not add up.
func (s *ROSSpeaker) stream(ctx context.Context, frames [][]byte, start time.Time) error {
	for i, frame := range frames {
		at := start.Add(max(0, time.Duration(i)*aacFrameTime-aacLeadTime))
		if err := sleepUntil(ctx, at); err != nil {
			return err
		}
		if err := s.Frame(ctx, frame); err != nil {
			return err
		}
	}
	return sleepUntil(ctx, start.Add(time.Duration(len(frames))*aacFrameTime+speakerDrain))
}

func sleepUntil(ctx context.Context, at time.Time) error {
	d := time.Until(at)
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// encodeAAC converts 16 kHz mono PCM to AAC-LC with ADTS headers, the format
// the robot's own microphone topic uses.
func encodeAAC(ctx context.Context, pcm []byte) ([]byte, error) {
	cmd := proc.NoWindow(exec.CommandContext(ctx, "ffmpeg", "-v", "error",
		"-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "pipe:0",
		"-c:a", "aac", "-profile:a", "aac_low", "-b:a", "32k", "-f", "adts", "pipe:1"))
	cmd.Stdin = bytes.NewReader(pcm)
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	aac, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("WAV to AAC conversion failed (ffmpeg required): %w: %s", err, stderr.String())
	}
	return aac, nil
}

// splitADTS cuts an ADTS stream into frames, headers included: the robot's
// decoder takes exactly one frame per message.
func splitADTS(data []byte) ([][]byte, error) {
	var frames [][]byte
	for len(data) > 0 {
		if len(data) < 7 || data[0] != 0xFF || data[1]&0xF6 != 0xF0 {
			return nil, fmt.Errorf("invalid AAC stream")
		}
		n := int(data[3]&3)<<11 | int(data[4])<<3 | int(data[5])>>5
		if n < 7 || n > len(data) {
			return nil, fmt.Errorf("invalid AAC frame length")
		}
		if n > aacFrameMax {
			return nil, fmt.Errorf("AAC frame of %d bytes exceeds the robot's limit of %d", n, aacFrameMax)
		}
		frames = append(frames, data[:n])
		data = data[n:]
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("no audio to play")
	}
	return frames, nil
}
