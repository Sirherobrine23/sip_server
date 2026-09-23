package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type radioWSControl struct {
	Event            string `json:"event"`
	Command          string `json:"command"`
	ConnectionID     string `json:"connection_id"`
	Channel          string `json:"channel"`
	ChannelID        string `json:"channel_id"`
	Format           string `json:"format"`
	OptimalFrameSize int    `json:"optimal_frame_size"`
	PTime            int    `json:"ptime"`
	Digit            string `json:"digit"`
}

type radioWSProfile struct {
	format       string
	sampleRate   int
	frameSize    int
	ffmpegCodec  string
	ffmpegFormat string
}

func radioWSProfileFor(format string, optimalFrameSize int) (radioWSProfile, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	p := radioWSProfile{format: format, frameSize: optimalFrameSize}
	switch format {
	case "ulaw":
		p.sampleRate = 8000
		p.ffmpegCodec = "pcm_mulaw"
		p.ffmpegFormat = "mulaw"
		if p.frameSize <= 0 {
			p.frameSize = 160
		}
	case "alaw":
		p.sampleRate = 8000
		p.ffmpegCodec = "pcm_alaw"
		p.ffmpegFormat = "alaw"
		if p.frameSize <= 0 {
			p.frameSize = 160
		}
	case "g722":
		p.sampleRate = 16000
		p.ffmpegCodec = "adpcm_g722"
		p.ffmpegFormat = "g722"
		if p.frameSize <= 0 {
			p.frameSize = 160
		}
	case "slin":
		p.sampleRate = 8000
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 320
		}
	case "slin12":
		p.sampleRate = 12000
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 480
		}
	case "slin16":
		p.sampleRate = 16000
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 640
		}
	case "slin24":
		p.sampleRate = 24000
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 960
		}
	case "slin32":
		p.sampleRate = 32000
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 1280
		}
	case "slin44":
		p.sampleRate = 44100
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 1764
		}
	case "slin48":
		p.sampleRate = 48000
		p.ffmpegCodec = "pcm_s16le"
		p.ffmpegFormat = "s16le"
		if p.frameSize <= 0 {
			p.frameSize = 1920
		}
	default:
		return radioWSProfile{}, fmt.Errorf("unsupported WebSocket media format %q", format)
	}
	return p, nil
}

type radioWSStream struct {
	frames <-chan []byte
	cancel context.CancelFunc
}

func (a *app) startRadioWSStream(parent context.Context, st radioStation, profile radioWSProfile, bufferFrames int) radioWSStream {
	ctx, cancel := context.WithCancel(parent)
	if bufferFrames < 8 {
		bufferFrames = 8
	}
	frames := make(chan []byte, bufferFrames)
	go a.runRadioWSFFmpeg(ctx, st, profile, frames)
	return radioWSStream{frames: frames, cancel: cancel}
}

func (a *app) runRadioWSFFmpeg(ctx context.Context, st radioStation, profile radioWSProfile, out chan<- []byte) {
	defer close(out)
	listenURL := a.radioListenURL(st)
	for ctx.Err() == nil {
		args := []string{
			"-nostdin", "-hide_banner", "-loglevel", "warning",
			"-user_agent", a.cfg.RadioGardenUserAgent,
			"-rw_timeout", "8000000",
			"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5",
			"-i", listenURL,
			"-vn", "-ac", "1", "-ar", strconv.Itoa(profile.sampleRate),
			"-c:a", profile.ffmpegCodec, "-f", profile.ffmpegFormat, "pipe:1",
		}
		cmd := exec.CommandContext(ctx, "ffmpeg", args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			log.Printf("radio %d websocket ffmpeg stdout: %v", st.ID, err)
			return
		}
		stderr, _ := cmd.StderrPipe()
		if err := cmd.Start(); err != nil {
			log.Printf("radio %d websocket ffmpeg start: %v", st.ID, err)
			if !sleepContext(ctx, time.Second) {
				return
			}
			continue
		}
		go func() {
			if stderr == nil {
				return
			}
			s := bufio.NewScanner(io.LimitReader(stderr, 128<<10))
			for s.Scan() {
				if ctx.Err() == nil {
					log.Printf("radio %d websocket ffmpeg: %s", st.ID, s.Text())
				}
			}
		}()

		pending := make([]byte, 0, profile.frameSize*20)
		readBuf := make([]byte, 32<<10)
		lastMedia := time.Now()
		for ctx.Err() == nil {
			n, readErr := stdout.Read(readBuf)
			if n > 0 {
				lastMedia = time.Now()
				pending = append(pending, readBuf[:n]...)
				for len(pending) >= profile.frameSize {
					// Keep one codec frame per queue item. The WebSocket handler
					// paces these at the negotiated ptime, so Radio Garden/HTTP
					// bursts cannot fill chan_websocket's much larger media queue.
					frame := make([]byte, profile.frameSize)
					copy(frame, pending[:profile.frameSize])
					pending = pending[profile.frameSize:]
					select {
					case out <- frame:
					case <-ctx.Done():
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
						return
					}
				}
			}
			if readErr != nil {
				if ctx.Err() == nil {
					log.Printf("radio %d websocket stream ended after %s: %v; reconnecting", st.ID, time.Since(lastMedia).Round(time.Millisecond), readErr)
				}
				break
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if !sleepContext(ctx, time.Second) {
			return
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func radioRemoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

func (a *app) radioMediaWebSocket(w http.ResponseWriter, r *http.Request) {
	allowed, err := parseCIDRList(a.cfg.RadioAudioAllowedCIDR)
	if err != nil {
		http.Error(w, "radio media ACL error", http.StatusInternalServerError)
		return
	}
	if !ipAllowed(radioRemoteIP(r), allowed) {
		log.Printf("radio WebSocket rejected peer %s", r.RemoteAddr)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"media"},
	})
	if err != nil {
		log.Printf("radio WebSocket accept from %s: %v", r.RemoteAddr, err)
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	if conn.Subprotocol() != "media" {
		_ = conn.Close(websocket.StatusPolicyViolation, "media subprotocol required")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	controls := make(chan radioWSControl, 32)
	readErr := make(chan error, 1)
	go func() {
		for {
			typ, payload, err := conn.Read(ctx)
			if err != nil {
				select {
				case readErr <- err:
				default:
				}
				return
			}
			if typ != websocket.MessageText {
				// Caller audio is not used by the radio service. DTMF arrives as
				// DTMF_END control events, independent from media flow.
				continue
			}
			var msg radioWSControl
			if err := json.Unmarshal(payload, &msg); err != nil {
				log.Printf("radio WebSocket control parse: %v: %q", err, string(payload))
				continue
			}
			select {
			case controls <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()

	var start radioWSControl
	startTimer := time.NewTimer(5 * time.Second)
	defer startTimer.Stop()
	for start.Event != "MEDIA_START" {
		select {
		case msg := <-controls:
			if msg.Event == "MEDIA_START" {
				start = msg
			}
		case err := <-readErr:
			log.Printf("radio WebSocket closed before MEDIA_START: %v", err)
			return
		case <-startTimer.C:
			log.Printf("radio WebSocket from %s: MEDIA_START timeout", r.RemoteAddr)
			return
		}
	}

	profile, err := radioWSProfileFor(start.Format, start.OptimalFrameSize)
	if err != nil {
		log.Printf("radio WebSocket %s: %v", start.ChannelID, err)
		_ = conn.Close(websocket.StatusUnsupportedData, err.Error())
		return
	}
	current, err := a.defaultRadio(ctx)
	if err != nil {
		log.Printf("radio WebSocket %s: no default radio: %v", start.ChannelID, err)
		_ = conn.Close(websocket.StatusInternalError, "no default radio")
		return
	}

	ptime := time.Duration(start.PTime) * time.Millisecond
	if ptime < 5*time.Millisecond || ptime > 120*time.Millisecond {
		ptime = 20 * time.Millisecond
	}
	prebufferDuration := 1500 * time.Millisecond
	maxBufferDuration := 5 * time.Second
	prebufferFrames := int((prebufferDuration + ptime - 1) / ptime)
	bufferFrames := int((maxBufferDuration + ptime - 1) / ptime)
	if bufferFrames < prebufferFrames+4 {
		bufferFrames = prebufferFrames + 4
	}

	stream := a.startRadioWSStream(ctx, current, profile, bufferFrames)
	defer stream.cancel()
	log.Printf("radio WebSocket %s: start id=%d title=%q codec=%s rate=%d frame=%d ptime=%s prebuffer=%s max-buffer=%s",
		start.ChannelID, current.ID, current.Title, profile.format, profile.sampleRate, profile.frameSize,
		ptime, prebufferDuration, maxBufferDuration)

	writeControl := func(command string) error {
		payload, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			return err
		}
		writeCtx, writeCancel := context.WithTimeout(ctx, 3*time.Second)
		defer writeCancel()
		return conn.Write(writeCtx, websocket.MessageText, payload)
	}

	paused := false
	var digits string
	var digitTimer *time.Timer
	var digitTimerC <-chan time.Time
	resetDigitTimer := func() {
		if digitTimer == nil {
			digitTimer = time.NewTimer(900 * time.Millisecond)
		} else {
			if !digitTimer.Stop() {
				select {
				case <-digitTimer.C:
				default:
				}
			}
			digitTimer.Reset(900 * time.Millisecond)
		}
		digitTimerC = digitTimer.C
	}
	clearDigitTimer := func() {
		if digitTimer != nil && !digitTimer.Stop() {
			select {
			case <-digitTimer.C:
			default:
			}
		}
		digitTimerC = nil
	}
	defer clearDigitTimer()

	mediaTicker := time.NewTicker(ptime)
	defer mediaTicker.Stop()
	playbackReady := false
	underruns := 0

	switchTo := func(id int64) {
		var next radioStation
		var err error
		if id == 0 {
			next, err = a.defaultRadio(ctx)
		} else {
			next, err = a.radioByID(ctx, id)
		}
		if err != nil {
			log.Printf("radio WebSocket %s: unknown/disabled id=%d", start.ChannelID, id)
			return
		}
		// Discard already queued audio from the previous station before the
		// first bytes of the new one arrive. This is what makes a DTMF switch
		// immediate even if the old station was delivered in a large burst.
		if err := writeControl("FLUSH_MEDIA"); err != nil {
			// Do not make DTMF switching depend on a best-effort queue flush.
			// If the control write failed because the WebSocket is gone, the
			// following media write will end the handler anyway.
			log.Printf("radio WebSocket %s: FLUSH_MEDIA: %v", start.ChannelID, err)
		}
		stream.cancel()
		current = next
		stream = a.startRadioWSStream(ctx, current, profile, bufferFrames)
		paused = false
		playbackReady = false
		underruns = 0
		log.Printf("radio WebSocket %s: switch id=%d title=%q codec=%s; buffering %s",
			start.ChannelID, current.ID, current.Title, profile.format, prebufferDuration)
	}
	commitDigits := func() {
		clearDigitTimer()
		if digits == "" {
			return
		}
		raw := digits
		digits = ""
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			log.Printf("radio WebSocket %s: invalid radio id %q", start.ChannelID, raw)
			return
		}
		switchTo(id)
	}

	for {
		select {
		case <-mediaTicker.C:
			if paused {
				continue
			}
			if !playbackReady {
				if len(stream.frames) < prebufferFrames {
					continue
				}
				playbackReady = true
				log.Printf("radio WebSocket %s: playback ready id=%d buffered=%s frames=%d",
					start.ChannelID, current.ID, time.Duration(len(stream.frames))*ptime, len(stream.frames))
			}

			select {
			case payload, ok := <-stream.frames:
				if !ok {
					playbackReady = false
					continue
				}
				writeCtx, writeCancel := context.WithTimeout(ctx, 3*time.Second)
				err := conn.Write(writeCtx, websocket.MessageBinary, payload)
				writeCancel()
				if err != nil {
					return
				}
			default:
				underruns++
				playbackReady = false
				if underruns == 1 || underruns%10 == 0 {
					log.Printf("radio WebSocket %s: playback underrun id=%d count=%d; rebuffering %s",
						start.ChannelID, current.ID, underruns, prebufferDuration)
				}
			}
		case msg := <-controls:
			switch msg.Event {
			case "DTMF_END":
				if msg.Digit == "" {
					continue
				}
				digit := msg.Digit[0]
				switch {
				case digit >= '0' && digit <= '9':
					if len(digits) < 6 {
						digits += string(digit)
						resetDigitTimer()
					}
				case digit == '#':
					commitDigits()
				case digit == '*':
					digits = ""
					clearDigitTimer()
					switchTo(0)
				}
			case "MEDIA_XOFF":
				paused = true
				log.Printf("radio WebSocket %s: media XOFF local-buffer=%s frames=%d",
					start.ChannelID, time.Duration(len(stream.frames))*ptime, len(stream.frames))
			case "MEDIA_XON":
				paused = false
				log.Printf("radio WebSocket %s: media XON local-buffer=%s frames=%d",
					start.ChannelID, time.Duration(len(stream.frames))*ptime, len(stream.frames))
			}
		case <-digitTimerC:
			commitDigits()
		case err := <-readErr:
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("radio WebSocket %s closed: %v", start.ChannelID, err)
			}
			return
		case <-ctx.Done():
			return
		}
	}
}
