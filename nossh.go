package main

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/aler9/goroslib"
	"github.com/aler9/goroslib/pkg/msgs/std_msgs"
	"github.com/gmkbenjamin/scoutdeck/internal/agent"
	"github.com/gmkbenjamin/scoutdeck/internal/docking"
)

// Docking checks and speaker playback without SSH (-no-ssh), using the topics
// the firmware itself uses for them.

// batteryReportEvery is how often the firmware repeats its battery report. It
// also reports each change of the charging state at once, but after a docking
// the app allows for one missed report before it calls the docking a failure.
const batteryReportEvery = time.Minute

// rosPower reads the charging state from the last battery report. The
// firmware's own docking decides whether it has contact from the same report.
func rosPower(context.Context) (docking.Power, error) {
	batteryMu.RLock()
	state, at := batteryChargeState, batteryAt
	batteryMu.RUnlock()
	if at.IsZero() || time.Since(at) > batteryFreshFor {
		return docking.Power{}, fmt.Errorf("charging status unavailable: no recent battery report from the robot")
	}
	p := docking.Power{ObservedAt: at}
	switch state {
	case 0:
		p.Status, p.Connected = "Charging", true
	case 1:
		p.Status = "Discharging"
	case 2:
		p.Status, p.Connected = "Full", true
	default:
		// The firmware reports "Not charging" (e.g. nearly full on the dock)
		// as unknown, so this is no proof of either.
		return docking.Power{}, fmt.Errorf("the robot reports an unknown charging state (it may be on the dock with a nearly full battery)")
	}
	return p, nil
}

// power checks for external power: over SSH when it is set up, else over ROS.
func (a *application) power(ctx context.Context) (docking.Power, error) {
	if a.audio != nil {
		return a.audio.Power(ctx)
	}
	return rosPower(ctx)
}

// play sends a WAV to the robot's speaker: over SSH when it is set up, else
// through the firmware's speaker node.
func (a *application) play(ctx context.Context, wav []byte) error {
	if a.audio != nil {
		return a.audio.Play(ctx, wav)
	}
	speaker := a.rosSpeaker
	if !a.ready.Load() || speaker == nil {
		return fmt.Errorf("the robot's speaker is not available")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return fmt.Errorf("the robot's speaker needs ffmpeg (%s)", ffmpegInstallHint())
	}
	return speaker.Play(ctx, wav)
}

// openROSSpeaker connects to the firmware's speaker node. The robot takes a
// moment to subscribe, so this runs when connecting rather than on first use.
func (a *application) openROSSpeaker(node *goroslib.Node) error {
	cmd, err := goroslib.NewPublisher(goroslib.PublisherConf{Node: node, Topic: "/speaker_cmd", Msg: &std_msgs.Int32{}})
	if err != nil {
		return err
	}
	a.speakerPubs = append(a.speakerPubs, cmd)
	audio, err := goroslib.NewPublisher(goroslib.PublisherConf{Node: node, Topic: "/net_audio_frame", Msg: &Frame{}})
	if err != nil {
		return err
	}
	a.speakerPubs = append(a.speakerPubs, audio)
	var seq atomic.Uint32
	a.rosSpeaker = &agent.ROSSpeaker{
		Command: func(ctx context.Context, c int32) error {
			if c == agent.SpeakerStart && (cmd.SubscriberCount() == 0 || audio.SubscriberCount() == 0) {
				return fmt.Errorf("the robot's speaker node is not connected to %s (check that the firewall allows incoming connections)", thisComputer())
			}
			return cmd.WriteSync(ctx, &std_msgs.Int32{Data: c})
		},
		Frame: func(ctx context.Context, data []byte) error {
			i := seq.Add(1)
			return audio.WriteSync(ctx, &Frame{Seq: i, Oseq: i, Stamp: uint64(time.Now().UnixMilli()), Type: Frame_AUDIO_STREAM_AAC,
				Par1: 16000, Par2: 16, Par3: 1, Data: data})
		},
	}
	return nil
}

func (a *application) closeROSSpeaker() {
	a.rosSpeaker = nil
	for _, p := range a.speakerPubs {
		if err := p.Close(); err != nil {
			log.Printf("speaker: %v", err)
		}
	}
	a.speakerPubs = nil
}
