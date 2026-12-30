package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

type audioCodec struct {
	name       string // "g722", "alaw", "ulaw"
	sdpName    string // "G722", "PCMA", "PCMU"
	pt         uint8
	rtpClock   uint32 // 8000 for PCMU, PCMA, and G722 (RFC 3551)
	sampleRate int    // 8000 for G.711, 16000 for G.722
	frameBytes int    // 160 bytes per 20ms frame
	tsStep     uint32 // 160 RTP timestamp ticks per 20ms frame
	silence    byte
}

var (
	codecG722 = audioCodec{
		name: "g722", sdpName: "G722", pt: 9, rtpClock: 8000,
		sampleRate: 16000, frameBytes: 160, tsStep: 160, silence: 0x00,
	}
	codecALaw = audioCodec{
		name: "alaw", sdpName: "PCMA", pt: 8, rtpClock: 8000,
		sampleRate: 8000, frameBytes: 160, tsStep: 160, silence: 0xD5,
	}
	codecULaw = audioCodec{
		name: "ulaw", sdpName: "PCMU", pt: 0, rtpClock: 8000,
		sampleRate: 8000, frameBytes: 160, tsStep: 160, silence: 0xFF,
	}
	preferredCodecs = []audioCodec{codecG722, codecALaw, codecULaw}
)

type negotiatedMedia struct {
	remoteAddr *net.UDPAddr
	codec      audioCodec
	dtmfPT     uint8 // 0 if not negotiated
}

func parseRemoteSDP(raw []byte) (negotiatedMedia, error) {
	var desc sdp.SessionDescription
	if err := desc.Unmarshal(raw); err != nil {
		return negotiatedMedia{}, fmt.Errorf("parse SDP: %w", err)
	}
	var sessionIP string
	if desc.ConnectionInformation != nil && desc.ConnectionInformation.Address != nil {
		sessionIP = desc.ConnectionInformation.Address.Address
	}

	for _, md := range desc.MediaDescriptions {
		if md.MediaName.Media != "audio" || md.MediaName.Port.Value <= 0 {
			continue
		}
		mediaIP := sessionIP
		if md.ConnectionInformation != nil && md.ConnectionInformation.Address != nil {
			mediaIP = md.ConnectionInformation.Address.Address
		}
		ip := net.ParseIP(mediaIP)
		if ip == nil {
			return negotiatedMedia{}, fmt.Errorf("invalid SDP media IP %q", mediaIP)
		}

		// Map payload type -> codec name from rtpmap attributes.
		rtpmap := map[uint8]string{}
		for _, attr := range md.Attributes {
			if attr.Key != "rtpmap" {
				continue
			}
			fields := strings.Fields(attr.Value)
			if len(fields) < 2 {
				continue
			}
			pt, err := strconv.Atoi(fields[0])
			if err != nil || pt < 0 || pt > 127 {
				continue
			}
			rtpmap[uint8(pt)] = strings.ToUpper(fields[1])
		}

		offeredPTs := map[uint8]bool{}
		var dtmfPT uint8
		for _, f := range md.MediaName.Formats {
			pt, err := strconv.Atoi(f)
			if err != nil || pt < 0 || pt > 127 {
				continue
			}
			u := uint8(pt)
			offeredPTs[u] = true
			if name, ok := rtpmap[u]; ok && strings.HasPrefix(name, "TELEPHONE-EVENT/8000") && dtmfPT == 0 {
				dtmfPT = u
			}
		}

		var chosen audioCodec
		found := false
		for _, c := range preferredCodecs {
			if offeredPTs[c.pt] {
				chosen = c
				found = true
				break
			}
		}
		if !found {
			return negotiatedMedia{}, errors.New("no supported audio codec in SDP offer (need G722, PCMA, or PCMU)")
		}

		return negotiatedMedia{
			remoteAddr: &net.UDPAddr{IP: ip, Port: md.MediaName.Port.Value},
			codec:      chosen,
			dtmfPT:     dtmfPT,
		}, nil
	}
	return negotiatedMedia{}, errors.New("no active audio media description in SDP")
}

func buildSDPAnswer(localIP string, rtpPort int, codec audioCodec, dtmfPT uint8) []byte {
	ipVer := "IP4"
	if ip := net.ParseIP(localIP); ip != nil && ip.To4() == nil {
		ipVer = "IP6"
	}
	formats := []string{strconv.Itoa(int(codec.pt))}
	var lines []string
	lines = append(lines,
		"v=0",
		fmt.Sprintf("o=voip-api %d %d IN %s %s", time.Now().Unix(), time.Now().Unix(), ipVer, localIP),
		"s=VoIP Lab",
		fmt.Sprintf("c=IN %s %s", ipVer, localIP),
		"t=0 0",
	)
	if dtmfPT > 0 {
		formats = append(formats, strconv.Itoa(int(dtmfPT)))
	}
	lines = append(lines,
		fmt.Sprintf("m=audio %d RTP/AVP %s", rtpPort, strings.Join(formats, " ")),
		fmt.Sprintf("a=rtpmap:%d %s/%d", codec.pt, codec.sdpName, codec.rtpClock),
	)
	if dtmfPT > 0 {
		lines = append(lines,
			fmt.Sprintf("a=rtpmap:%d telephone-event/8000", dtmfPT),
			fmt.Sprintf("a=fmtp:%d 0-16", dtmfPT),
		)
	}
	lines = append(lines, "a=ptime:20", "a=sendrecv", "")
	return []byte(strings.Join(lines, "\r\n"))
}

func buildSDPOffer(localIP string, rtpPort int) []byte {
	ipVer := "IP4"
	if ip := net.ParseIP(localIP); ip != nil && ip.To4() == nil {
		ipVer = "IP6"
	}
	lines := []string{
		"v=0",
		fmt.Sprintf("o=voip-api %d %d IN %s %s", time.Now().Unix(), time.Now().Unix(), ipVer, localIP),
		"s=VoIP Lab",
		fmt.Sprintf("c=IN %s %s", ipVer, localIP),
		"t=0 0",
		fmt.Sprintf("m=audio %d RTP/AVP 9 8 0 101", rtpPort),
		"a=rtpmap:9 G722/8000",
		"a=rtpmap:8 PCMA/8000",
		"a=rtpmap:0 PCMU/8000",
		"a=rtpmap:101 telephone-event/8000",
		"a=fmtp:101 0-16",
		"a=ptime:20",
		"a=sendrecv",
		"",
	}
	return []byte(strings.Join(lines, "\r\n"))
}

var dtmfEventMap = [16]byte{
	'0', '1', '2', '3', '4', '5', '6', '7',
	'8', '9', '*', '#', 'A', 'B', 'C', 'D',
}

type rtpSession struct {
	conn      *net.UDPConn
	localPort int
	codec     audioCodec
	dtmfPT    uint8

	remoteMu   sync.RWMutex
	remoteAddr *net.UDPAddr

	ssrc      uint32
	seq       uint16
	timestamp uint32
	writeMu   sync.Mutex

	audioIn chan []byte
	dtmfIn  chan byte

	closeOnce sync.Once
	closed    atomic.Bool
	done      chan struct{}
}

func newRTPSession(codec audioCodec, dtmfPT uint8, remote *net.UDPAddr) (*rtpSession, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	s := &rtpSession{
		conn:       conn,
		localPort:  conn.LocalAddr().(*net.UDPAddr).Port,
		codec:      codec,
		dtmfPT:     dtmfPT,
		remoteAddr: remote,
		ssrc:       binary.BigEndian.Uint32(rnd[0:4]),
		seq:        binary.BigEndian.Uint16(rnd[4:6]),
		audioIn:    make(chan []byte, 64),
		dtmfIn:     make(chan byte, 32),
		done:       make(chan struct{}),
	}
	return s, nil
}

func (s *rtpSession) setRemote(remote *net.UDPAddr, codec audioCodec, dtmfPT uint8) {
	s.remoteMu.Lock()
	s.remoteAddr = remote
	s.codec = codec
	s.dtmfPT = dtmfPT
	s.remoteMu.Unlock()
}

func (s *rtpSession) start() {
	go s.readLoop()
}

func (s *rtpSession) close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.done)
		_ = s.conn.Close()
	})
}

func (s *rtpSession) readLoop() {
	defer close(s.audioIn)
	defer close(s.dtmfIn)

	buf := make([]byte, 2048)
	var lastDTMFTimestamp uint32
	hasLastDTMF := false

	for !s.closed.Load() {
		_ = s.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		var pkt rtp.Packet
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			continue
		}

		// Symmetric RTP: learn actual remote media address if it changed.
		s.remoteMu.Lock()
		if addr != nil && (s.remoteAddr == nil || !s.remoteAddr.IP.Equal(addr.IP) || s.remoteAddr.Port != addr.Port) {
			s.remoteAddr = &net.UDPAddr{IP: append(net.IP(nil), addr.IP...), Port: addr.Port}
		}
		audioPT := s.codec.pt
		dtmfPT := s.dtmfPT
		s.remoteMu.Unlock()

		if dtmfPT > 0 && pkt.PayloadType == dtmfPT && len(pkt.Payload) >= 4 {
			event := pkt.Payload[0]
			endBit := (pkt.Payload[1] & 0x80) != 0
			if event < 16 && (!hasLastDTMF || pkt.Timestamp != lastDTMFTimestamp) {
				if endBit {
					hasLastDTMF = true
					lastDTMFTimestamp = pkt.Timestamp
					digit := dtmfEventMap[event]
					select {
					case s.dtmfIn <- digit:
					default:
					}
				}
			}
			continue
		}

		if pkt.PayloadType == audioPT && len(pkt.Payload) > 0 {
			cp := make([]byte, len(pkt.Payload))
			copy(cp, pkt.Payload)
			select {
			case s.audioIn <- cp:
			default:
				// Drop oldest to keep latency low.
				select {
				case <-s.audioIn:
				default:
				}
				select {
				case s.audioIn <- cp:
				default:
				}
			}
		}
	}
}

func (s *rtpSession) sendFrame(payload []byte) error {
	s.remoteMu.RLock()
	dst := s.remoteAddr
	codec := s.codec
	s.remoteMu.RUnlock()
	if dst == nil || s.closed.Load() {
		return nil
	}

	s.writeMu.Lock()
	pkt := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    codec.pt,
			SequenceNumber: s.seq,
			Timestamp:      s.timestamp,
			SSRC:           s.ssrc,
		},
		Payload: payload,
	}
	s.seq++
	s.timestamp += codec.tsStep
	s.writeMu.Unlock()

	raw, err := pkt.Marshal()
	if err != nil {
		return err
	}
	_, err = s.conn.WriteToUDP(raw, dst)
	return err
}

func (s *rtpSession) sendSilence(ctx context.Context, d time.Duration) {
	frames := int(d / (20 * time.Millisecond))
	if frames <= 0 {
		return
	}
	s.remoteMu.RLock()
	codec := s.codec
	s.remoteMu.RUnlock()
	frame := bytes.Repeat([]byte{codec.silence}, codec.frameBytes)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for i := 0; i < frames; i++ {
		if err := s.sendFrame(frame); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-ticker.C:
		}
	}
}

func (s *rtpSession) playFrames(ctx context.Context, frames [][]byte) {
	if len(frames) == 0 {
		return
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for _, f := range frames {
		if err := s.sendFrame(f); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-ticker.C:
		}
	}
}

func (s *rtpSession) playPCM(ctx context.Context, pcm []int16) error {
	s.remoteMu.RLock()
	codec := s.codec
	s.remoteMu.RUnlock()
	encoded, err := encodePCM16(ctx, pcm, codec)
	if err != nil {
		return err
	}
	var frames [][]byte
	for off := 0; off < len(encoded); off += codec.frameBytes {
		end := off + codec.frameBytes
		var frame []byte
		if end <= len(encoded) {
			frame = encoded[off:end]
		} else {
			frame = make([]byte, codec.frameBytes)
			copy(frame, encoded[off:])
			for i := len(encoded) - off; i < codec.frameBytes; i++ {
				frame[i] = codec.silence
			}
		}
		frames = append(frames, frame)
	}
	s.playFrames(ctx, frames)
	return nil
}

// generateSinePCM generates a single- or dual-frequency sine wave in signed 16-bit PCM.
// amplitude is peak relative to full scale (0..1); 0 dBm0 in G.711 is ~0.694 (22740/32768).
func generateSinePCM(sampleRate int, duration time.Duration, amplitude float64, freqs ...float64) []int16 {
	n := int(float64(sampleRate) * duration.Seconds())
	if n <= 0 || len(freqs) == 0 {
		return nil
	}
	out := make([]int16, n)
	scale := (amplitude * 32767.0) / float64(len(freqs))
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		var v float64
		for _, f := range freqs {
			v += math.Sin(2 * math.Pi * f * t)
		}
		sample := int32(math.Round(v * scale))
		if sample > 32767 {
			sample = 32767
		} else if sample < -32768 {
			sample = -32768
		}
		out[i] = int16(sample)
	}
	return out
}

var dtmfToneFreqs = map[byte][2]float64{
	'1': {697, 1209}, '2': {697, 1336}, '3': {697, 1477}, 'A': {697, 1633},
	'4': {770, 1209}, '5': {770, 1336}, '6': {770, 1477}, 'B': {770, 1633},
	'7': {852, 1209}, '8': {852, 1336}, '9': {852, 1477}, 'C': {852, 1633},
	'*': {941, 1209}, '0': {941, 1336}, '#': {941, 1477}, 'D': {941, 1633},
}

func (s *rtpSession) playTone(ctx context.Context, duration time.Duration, amplitude float64, freqs ...float64) {
	s.remoteMu.RLock()
	sr := s.codec.sampleRate
	s.remoteMu.RUnlock()
	pcm := generateSinePCM(sr, duration, amplitude, freqs...)
	_ = s.playPCM(ctx, pcm)
}

func encodePCM16(ctx context.Context, pcm []int16, codec audioCodec) ([]byte, error) {
	switch codec.name {
	case "ulaw":
		out := make([]byte, len(pcm))
		for i, v := range pcm {
			out[i] = linearToULaw(v)
		}
		return out, nil
	case "alaw":
		out := make([]byte, len(pcm))
		for i, v := range pcm {
			out[i] = linearToALaw(v)
		}
		return out, nil
	case "g722":
		raw := pcm16ToLE(pcm)
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-nostdin", "-hide_banner", "-loglevel", "error",
			"-f", "s16le", "-ar", strconv.Itoa(codec.sampleRate), "-ac", "1", "-i", "pipe:0",
			"-c:a", "adpcm_g722", "-f", "g722", "pipe:1",
		)
		cmd.Stdin = bytes.NewReader(raw)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("ffmpeg g722 encode: %w", err)
		}
		return out.Bytes(), nil
	default:
		return nil, fmt.Errorf("unsupported codec %q", codec.name)
	}
}

func decodeToWAV(ctx context.Context, raw []byte, codec audioCodec) ([]byte, error) {
	var pcm []int16
	switch codec.name {
	case "ulaw":
		pcm = make([]int16, len(raw))
		for i, b := range raw {
			pcm[i] = uLawToLinear(b)
		}
	case "alaw":
		pcm = make([]int16, len(raw))
		for i, b := range raw {
			pcm[i] = aLawToLinear(b)
		}
	case "g722":
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-nostdin", "-hide_banner", "-loglevel", "error",
			"-f", "g722", "-i", "pipe:0",
			"-f", "s16le", "-ar", strconv.Itoa(codec.sampleRate), "-ac", "1", "pipe:1",
		)
		cmd.Stdin = bytes.NewReader(raw)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("ffmpeg g722 decode: %w", err)
		}
		pcm = leToPCM16(out.Bytes())
	default:
		return nil, fmt.Errorf("unsupported codec %q", codec.name)
	}
	return buildWAV(pcm, codec.sampleRate), nil
}

func pcm16ToLE(pcm []int16) []byte {
	out := make([]byte, len(pcm)*2)
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(v))
	}
	return out
}

func leToPCM16(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
	}
	return out
}

func buildWAV(pcm []int16, sampleRate int) []byte {
	dataBytes := len(pcm) * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16) // PCM fmt chunk size
	binary.LittleEndian.PutUint16(buf[20:22], 1)  // PCM format
	binary.LittleEndian.PutUint16(buf[22:24], 1)  // mono
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2)) // byte rate
	binary.LittleEndian.PutUint16(buf[32:34], 2)                    // block align
	binary.LittleEndian.PutUint16(buf[34:36], 16)                   // bits per sample
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(buf[44+i*2:], uint16(v))
	}
	return buf
}

// ITU-T G.711 mu-law / A-law conversion helpers.
func linearToULaw(sample int16) byte {
	const (
		bias = 0x84
		clip = 32635
	)
	sign := byte(0)
	s := int(sample)
	if s < 0 {
		sign = 0x80
		s = -s
	}
	if s > clip {
		s = clip
	}
	s += bias
	exp := byte(7)
	for expMask := 0x4000; (s&expMask) == 0 && exp > 0; expMask >>= 1 {
		exp--
	}
	mantissa := byte((s >> (exp + 3)) & 0x0F)
	return ^(sign | (exp << 4) | mantissa)
}

func uLawToLinear(u byte) int16 {
	u = ^u
	sign := u & 0x80
	exp := (u >> 4) & 0x07
	mantissa := u & 0x0F
	t := ((int(mantissa) << 3) + 0x84) << exp
	t -= 0x84
	if sign != 0 {
		return int16(-t)
	}
	return int16(t)
}

func linearToALaw(sample int16) byte {
	s := int(sample)
	sign := byte(0)
	if s >= 0 {
		sign = 0x80
	} else {
		s = -s - 1
	}
	if s > 32767 {
		s = 32767
	}
	var exp, mantissa byte
	if s >= 256 {
		exp = 7
		for mask := 0x4000; (s&mask) == 0 && exp > 1; mask >>= 1 {
			exp--
		}
		mantissa = byte((s >> (exp + 3)) & 0x0F)
	} else {
		exp = 0
		mantissa = byte((s >> 4) & 0x0F)
	}
	return (sign | (exp << 4) | mantissa) ^ 0x55
}

func aLawToLinear(a byte) int16 {
	a ^= 0x55
	sign := a & 0x80
	exp := (a & 0x70) >> 4
	mantissa := a & 0x0F
	t := int(mantissa) << 4
	if exp == 0 {
		t += 8
	} else {
		t += 0x108
		t <<= (exp - 1)
	}
	if sign == 0 {
		return int16(-t)
	}
	return int16(t)
}
