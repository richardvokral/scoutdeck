package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

// adtsFrame builds one frame of n bytes whose payload is filled with tag.
func adtsFrame(n int, tag byte) []byte {
	f := bytes.Repeat([]byte{tag}, n)
	copy(f, []byte{0xFF, 0xF1, 0x60, 0x40 | byte(n>>11), byte(n >> 3), byte(n<<5) | 0x1F, 0xFC})
	return f
}

func TestSplitADTS(t *testing.T) {
	want := [][]byte{adtsFrame(7, 0), adtsFrame(200, 1), adtsFrame(1024, 2)}
	got, err := splitADTS(slices.Concat(want...))
	if err != nil || len(got) != len(want) {
		t.Fatalf("%d frames, %v", len(got), err)
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("frame %d differs", i)
		}
	}
	for name, bad := range map[string][]byte{
		"empty":     nil,
		"no sync":   bytes.Repeat([]byte{1}, 50),
		"truncated": adtsFrame(200, 1)[:150],
		"too large": adtsFrame(1025, 1),
		"trailing":  append(adtsFrame(200, 1), 0xFF),
	} {
		if _, err := splitADTS(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type speakerLog struct {
	events []string
	at     []time.Time
}

func (l *speakerLog) speaker(frames int) *ROSSpeaker {
	add := func(e string) { l.events, l.at = append(l.events, e), append(l.at, time.Now()) }
	return &ROSSpeaker{
		settle: 20 * time.Millisecond,
		encode: func(context.Context, []byte) ([]byte, error) {
			return bytes.Repeat(adtsFrame(100, 1), frames), nil
		},
		Command: func(_ context.Context, c int32) error {
			add(map[int32]string{SpeakerStart: "start", SpeakerStop: "stop"}[c])
			return nil
		},
		Frame: func(context.Context, []byte) error { add("frame"); return nil },
	}
}

func TestROSSpeakerPacesFramesBetweenStartAndStop(t *testing.T) {
	var l speakerLog
	const frames = 10
	if err := l.speaker(frames).Play(context.Background(), testWAV()); err != nil {
		t.Fatal(err)
	}
	if len(l.events) != frames+2 || l.events[0] != "start" || l.events[frames+1] != "stop" {
		t.Fatal(l.events)
	}
	// Never more than the head start ahead of real time, or the robot drops
	// frames, and stop only after everything had time to play.
	begin := l.at[1]
	for i := 0; i < frames; i++ {
		if ahead := time.Duration(i)*aacFrameTime - l.at[1+i].Sub(begin); ahead > aacLeadTime+aacFrameTime {
			t.Errorf("frame %d sent %v early", i, ahead)
		}
	}
	if played := l.at[frames+1].Sub(begin); played < frames*aacFrameTime {
		t.Errorf("stopped after %v", played)
	}
}

func TestROSSpeakerStopsOnCancelAndError(t *testing.T) {
	var l speakerLog
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := l.speaker(100).Play(ctx, testWAV()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if l.events[len(l.events)-1] != "stop" {
		t.Fatal("not stopped after cancellation", l.events)
	}

	l = speakerLog{}
	s := l.speaker(5)
	broken := errors.New("connection lost")
	s.Frame = func(context.Context, []byte) error { return broken }
	if err := s.Play(context.Background(), testWAV()); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if !slices.Equal(l.events, []string{"start", "stop"}) {
		t.Fatal(l.events)
	}

	// Nothing is sent when the robot's speaker cannot be started.
	l = speakerLog{}
	s = l.speaker(5)
	s.Command = func(context.Context, int32) error { return broken }
	if err := s.Play(context.Background(), testWAV()); !errors.Is(err, broken) || len(l.events) != 0 {
		t.Fatal(err, l.events)
	}
	if err := s.Play(context.Background(), []byte("not a WAV")); err == nil {
		t.Fatal("bad WAV accepted")
	}
}

func TestEncodeAACWithRealFFmpeg(t *testing.T) {
	if os.Getenv("SCOUTDECK_FFMPEG_TEST") == "" {
		t.Skip("set SCOUTDECK_FFMPEG_TEST=1 to encode with the real ffmpeg on PATH")
	}
	aac, err := encodeAAC(context.Background(), make([]byte, 32000))
	if err != nil {
		t.Fatal(err)
	}
	frames, err := splitADTS(aac)
	if err != nil {
		t.Fatal(err)
	}
	// One second is 15.6 frames; encoders add up to two of padding.
	if len(frames) < 15 || len(frames) > 19 {
		t.Fatalf("%d frames", len(frames))
	}
}
