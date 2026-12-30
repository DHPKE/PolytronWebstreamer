package main

// Sound as AES3 (TR-10-12, SMPTE ST 2110-31). Such a stream holds either plain
// sound or undecoded sound such as Dolby in bursts, and may change between the
// two at any time. The helper does the packing and tells them apart (aes3.c).
// Undecoded sound comes from inputs that the sender reads itself; the finished
// stream has decoded sound only.

import "fmt"

func (s StreamInfo) aes3() bool { return s.Codec == "AM824" }

func (o TR10Output) audioCodec() string {
	if o.AES3 {
		return "AM824"
	}
	return "L24"
}

// sendsBursts tells how undecoded sound can come from the channel's input to
// the sender, as its option --bursts: "" not at all.
func (c Channel) sendsBursts(p Program) string {
	if c.URL == tr10Scheme {
		if s, err := c.TR10In.Audio.stream("audio"); err == nil && s.aes3() && !c.TR10In.Audio.Off {
			return "helper"
		}
	} else if p.dolby > 0 {
		return "ts"
	}
	return ""
}

func mapDolby(p Program) string {
	if p.Number > 0 {
		return fmt.Sprintf("0:p:%d:a:%d", p.Number, p.dolby-1)
	}
	return fmt.Sprintf("0:a:%d", p.dolby-1)
}

var (
	// The undecoded frames with their times, for descriptor 7 of the helper.
	tr10Bursts = []string{"-c:a", "copy", "-f", "mpegts", "-pes_payload_size", "0", "-muxdelay", "0", "-muxpreload", "0",
		"-avoid_negative_ts", "disabled", "-flush_packets", "1", "pipe:7"}
	// The helper starts it once such sound arrives. As a bare stream FFmpeg
	// swallowed the first frame and answered two frames late.
	tr10Decoder = []string{"-v", "error", "-probesize", "32", "-analyzeduration", "0", "-fflags", "noparse", "-f", "spdif", "-i", "pipe:0",
		"-ac", "2", "-ar", "48000", "-f", "s32le", "-flush_packets", "1", "pipe:1"}
)

// soundKind names what a received AES3 stream carries now. problem is for the
// interface: the channel is silent.
func (e tr10Event) soundKind() (name, problem string) {
	switch e.Undecoded {
	case 0:
		return "plain sound", ""
	case 1:
		name = "Dolby Digital"
	case 16, 21:
		name = "Dolby Digital Plus"
	case 28:
		name = "Dolby E"
	case 32: // from the helper
		return "unknown", "the received sound is marked as undecoded, and nothing in it can be decoded"
	default:
		name = fmt.Sprintf("undecoded sound of type %d", e.Undecoded)
	}
	if !e.Decoded {
		problem = "the received sound is " + name + ", which this server cannot decode"
	}
	return name, problem
}
