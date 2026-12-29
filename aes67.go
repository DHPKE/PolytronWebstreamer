package main

// AES67 sound: 48 kHz, 24 bit, stereo, one RTP packet per millisecond. The RTP
// timestamps follow the system clock in TAI (the PTP time scale), so receivers
// that run on the same PTP clock line the sound up. Keep the system clock on
// PTP with linuxptp (ptp4l and phc2sys); without it the stream still plays on
// most receivers, but drifts against PTP-locked devices.

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"sync"
	"syscall"
	"time"
)

const (
	aes67Rate    = 48000
	aes67Frame   = 6  // bytes per sample frame: 2 channels of 24 bit
	aes67Samples = 48 // per packet: 1 ms
	aes67Packet  = aes67Samples * aes67Frame
	msBytes      = aes67Packet // one millisecond of sound
	// FFmpeg hands over sound in pieces of 20 ms or more. The buffer starts
	// with 60 ms and is steered so that its lowest point stays near 20 ms.
	aes67Start    = 60 * msBytes
	aes67Low      = 20 * msBytes
	aes67TooMuch  = 500 * msBytes
	aes67MaxFix   = 480 // sample frames to skip or repeat per second at most (1 %)
	aes67NoSignal = 15 * time.Second
	aes67MaxOff   = 20 * time.Millisecond // between the clock and the timestamps
)

// taiNow is the time in TAI, the time scale of PTP: the system clock (UTC)
// plus the kernel's TAI offset. With linuxptp, phc2sys keeps the system clock
// on the PTP clock. Many systems never set the kernel's offset; then the
// offset valid since 2017 is used, so the timestamps still match PTP.
func taiNow() time.Time {
	return time.Now().Add(taiOffset())
}

const taiSince2017 = 37 * time.Second

var warnTAI sync.Once

func taiOffset() time.Duration {
	var tx syscall.Timex
	if _, err := syscall.Adjtimex(&tx); err == nil && tx.Tai > 0 {
		return time.Duration(tx.Tai) * time.Second
	}
	warnTAI.Do(func() {
		log.Printf("AES67: the system knows no TAI offset, using %v (chrony or ntpd with leapsectz, or phc2sys, can set it)", taiSince2017)
	})
	return taiSince2017
}

// rtpTimestamp counts samples since 1970 in TAI, wrapped to 32 bits (AES67 with mediaclk:direct=0).
func rtpTimestamp(t time.Time) uint32 {
	return uint32(t.Unix()*aes67Rate + int64(t.Nanosecond())*aes67Rate/1e9)
}

// pcmBuffer sits between FFmpeg and the paced sender.
type pcmBuffer struct {
	mu   sync.Mutex
	data []byte
	last time.Time // when data last arrived
	done bool

	playing bool
	low     int // lowest fill in the current second
	packets int // packets in the current second
	fix     int // sample frames still to skip (>0) or repeat (<0)
}

func (b *pcmBuffer) fill(r io.Reader) {
	buf := make([]byte, 16*1024)
	for {
		n, err := r.Read(buf)
		b.mu.Lock()
		if n > 0 {
			b.data = append(b.data, buf[:n]...)
			b.last = time.Now()
		}
		if err != nil {
			b.done = true
		}
		b.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (b *pcmBuffer) ended() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.done
}

// take returns the next packet's samples, or false when the input ended or
// stays silent. Silence is sent until enough sound is buffered. The source and
// this server's clock never run at exactly the same speed, so once a second
// the lowest fill is compared with the aim, and the difference is evened out
// over the next second by skipping or repeating single sample frames.
func (b *pcmBuffer) take(out []byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done || (!b.last.IsZero() && time.Since(b.last) > aes67NoSignal) {
		return false
	}
	if !b.playing {
		if len(b.data) < aes67Start {
			clear(out)
			return true
		}
		b.playing, b.low, b.packets, b.fix = true, len(b.data), 0, 0
	}
	if len(b.data) > aes67TooMuch {
		b.data = b.data[len(b.data)-aes67Start:] // the source stalled and then caught up: jump
		b.low, b.packets, b.fix = len(b.data), 0, 0
	}
	if len(b.data) < aes67Packet {
		clear(out)
		b.playing = false // ran dry: fill up again
		return true
	}
	b.low = min(b.low, len(b.data))
	if b.packets++; b.packets == 1000 {
		b.fix = max(-aes67MaxFix, min(aes67MaxFix, (b.low-aes67Low)/aes67Frame))
		b.low, b.packets = len(b.data), 0
	}
	switch {
	case b.fix > 0 && len(b.data) >= aes67Packet+aes67Frame:
		b.data = b.data[aes67Frame:] // skip one sample frame
		b.fix--
	case b.fix < 0:
		// Repeat the last sample frame of this packet's sound.
		copy(out, b.data[:aes67Packet-aes67Frame])
		copy(out[aes67Packet-aes67Frame:], out[aes67Packet-2*aes67Frame:aes67Packet-aes67Frame])
		b.data = b.data[aes67Packet-aes67Frame:]
		b.fix++
		return true
	}
	copy(out, b.data[:aes67Packet])
	b.data = b.data[aes67Packet:]
	if len(b.data) == 0 {
		b.data = nil
	}
	return true
}

// sendAES67 reads raw PCM (s24be, 48 kHz, stereo) and sends it as AES67 until
// the input ends or stays silent. Returning makes the caller restart FFmpeg.
func sendAES67(r io.Reader, group string, ifaceIP string, ttl int, onSend func()) error {
	ip, port, err := splitGroup(group, false)
	if err != nil {
		return err
	}
	conn, err := multicastSocket(ifaceIP, ttl)
	if err != nil {
		return err
	}
	defer conn.Close()
	dst := &net.UDPAddr{IP: ip, Port: port}

	buf := &pcmBuffer{last: time.Now()}
	go buf.fill(r)

	pkt := make([]byte, 12+aes67Packet)
	pkt[0], pkt[1] = 0x80, aes67Payload
	binary.BigEndian.PutUint32(pkt[8:], rand.Uint32()) // SSRC
	seq := uint16(rand.Uint32())
	start := taiNow()
	ts0 := rtpTimestamp(start)
	wall := time.Now()
	for n := int64(0); ; n++ {
		// Packet n leaves at start + n ms and carries the samples of that millisecond.
		due := wall.Add(time.Duration(n) * time.Millisecond)
		if wait := time.Until(due); wait > 0 {
			time.Sleep(wait)
		} else if wait < -200*time.Millisecond {
			// The machine stalled: start counting from now instead of sending a burst.
			start, wall, n = taiNow(), time.Now(), 0
			ts0 = rtpTimestamp(start)
		}
		if n%1000 == 999 {
			// The system clock was set, or the packets drifted away from it
			// over weeks: the timestamps must follow the clock.
			if off := taiNow().Round(0).Sub(start.Round(0)) - time.Duration(n)*time.Millisecond; off > aes67MaxOff || off < -aes67MaxOff {
				start, wall, n = taiNow(), time.Now(), 0
				ts0 = rtpTimestamp(start)
			}
		}
		if !buf.take(pkt[12:]) {
			if buf.ended() {
				return nil
			}
			return errors.New("no sound arrives")
		}
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[4:], ts0+uint32(n*aes67Samples))
		seq++
		if _, err := conn.WriteToUDP(pkt, dst); err != nil {
			return err
		}
		if onSend != nil && n%1000 == 0 {
			onSend()
		}
	}
}
