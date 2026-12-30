package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

type sipAppServer struct {
	app           *app
	ua            *sipgo.UserAgent
	srv           *sipgo.Server
	client        *sipgo.Client
	dialogSrv     *sipgo.DialogServerCache
	dialogUA      sipgo.DialogUA
	advertiseIP   string
	listenPort    int
	clientDialogs sync.Map // dialogID -> *sipgo.DialogClientSession
}

func (a *app) startSIPServer(ctx context.Context) (*sipAppServer, error) {
	host, portStr, err := net.SplitHostPort(a.cfg.SIPListen)
	if err != nil {
		return nil, fmt.Errorf("invalid VOIP_SIP_LISTEN %q: %w", a.cfg.SIPListen, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid SIP port %q", portStr)
	}
	if host == "" {
		host = "0.0.0.0"
	}

	advIP := strings.TrimSpace(a.cfg.SIPAdvertiseIP)
	if advIP == "" {
		advIP = detectOutboundIP(a.cfg.OpenSIPSInternal)
	}
	if advIP == "" {
		advIP = "10.4.0.26"
	}

	ua, err := sipgo.NewUA(
		sipgo.WithUserAgent("voip-api-sipgo"),
		sipgo.WithUserAgentHostname(advIP),
	)
	if err != nil {
		return nil, fmt.Errorf("sipgo NewUA: %w", err)
	}

	srv, err := sipgo.NewServer(ua)
	if err != nil {
		_ = ua.Close()
		return nil, fmt.Errorf("sipgo NewServer: %w", err)
	}

	client, err := sipgo.NewClient(ua, sipgo.WithClientHostname(advIP))
	if err != nil {
		_ = srv.Close()
		_ = ua.Close()
		return nil, fmt.Errorf("sipgo NewClient: %w", err)
	}

	contact := sip.ContactHeader{
		Address: sip.Uri{
			User: "voip-api",
			Host: advIP,
			Port: port,
		},
	}

	s := &sipAppServer{
		app:         a,
		ua:          ua,
		srv:         srv,
		client:      client,
		dialogSrv:   sipgo.NewDialogServerCache(client, contact),
		dialogUA:    sipgo.DialogUA{Client: client, ContactHDR: contact},
		advertiseIP: advIP,
		listenPort:  port,
	}

	srv.OnInvite(s.handleInvite)
	srv.OnAck(s.handleAck)
	srv.OnBye(s.handleBye)
	srv.OnCancel(s.handleCancel)
	srv.OnOptions(func(req *sip.Request, tx sip.ServerTransaction) {
		res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
		_ = tx.Respond(res)
	})

	listenAddr := net.JoinHostPort(host, strconv.Itoa(port))
	go func() {
		log.Printf("sipgo server listening on udp %s (advertise=%s:%d)", listenAddr, advIP, port)
		if err := srv.ListenAndServe(ctx, "udp", listenAddr); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("sipgo server stopped: %v", err)
		}
	}()
	return s, nil
}

func (s *sipAppServer) close() {
	_ = s.srv.Close()
	_ = s.ua.Close()
}

func detectOutboundIP(targetAddr string) string {
	conn, err := net.DialTimeout("udp4", targetAddr, time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
		return addr.IP.String()
	}
	return ""
}

func (s *sipAppServer) handleInvite(req *sip.Request, tx sip.ServerTransaction) {
	ext := strings.TrimSpace(req.Recipient.User)
	caller := ""
	if from := req.From(); from != nil {
		caller = strings.TrimSpace(from.Address.User)
	}

	switch ext {
	case "600", "601", "602", "603", "604", "605", "606", "607", "608", "609":
	default:
		_ = tx.Respond(sip.NewResponseFromRequest(req, sip.StatusNotFound, "Not Found", nil))
		return
	}

	media, err := parseRemoteSDP(req.Body())
	if err != nil {
		log.Printf("sipgo INVITE %s from %s: bad SDP: %v", ext, caller, err)
		_ = tx.Respond(sip.NewResponseFromRequest(req, sip.StatusNotAcceptableHere, "Not Acceptable Here", nil))
		return
	}

	rtpSess, err := newRTPSession(media.codec, media.dtmfPT, media.remoteAddr)
	if err != nil {
		log.Printf("sipgo INVITE %s: RTP bind failed: %v", ext, err)
		_ = tx.Respond(sip.NewResponseFromRequest(req, sip.StatusInternalServerError, "RTP Error", nil))
		return
	}

	dialog, err := s.dialogSrv.ReadInvite(req, tx)
	if err != nil {
		rtpSess.close()
		log.Printf("sipgo ReadInvite %s: %v", ext, err)
		return
	}

	_ = dialog.Respond(sip.StatusTrying, "Trying", nil)
	answerSDP := buildSDPAnswer(s.advertiseIP, rtpSess.localPort, media.codec, media.dtmfPT)
	if err := dialog.RespondSDP(answerSDP); err != nil {
		rtpSess.close()
		_ = dialog.Close()
		log.Printf("sipgo RespondSDP %s: %v", ext, err)
		return
	}

	log.Printf("sipgo call answered: ext=%s caller=%s codec=%s dtmf_pt=%d remote=%s local_rtp=%d",
		ext, caller, media.codec.name, media.dtmfPT, media.remoteAddr, rtpSess.localPort)

	rtpSess.start()
	go s.runExtension(dialog, rtpSess, ext, caller)
}

func (s *sipAppServer) handleAck(req *sip.Request, tx sip.ServerTransaction) {
	if err := s.dialogSrv.ReadAck(req, tx); err != nil {
		log.Printf("sipgo ACK: %v", err)
	}
}

func (s *sipAppServer) handleBye(req *sip.Request, tx sip.ServerTransaction) {
	if err := s.dialogSrv.ReadBye(req, tx); err == nil {
		return
	}
	// Check active outbound client dialogs (e.g. web "Test Phone").
	if id, err := sip.DialogIDFromRequestUAS(req); err == nil {
		if raw, ok := s.clientDialogs.Load(id); ok {
			d := raw.(*sipgo.DialogClientSession)
			if err := d.ReadBye(req, tx); err != nil {
				log.Printf("sipgo client BYE: %v", err)
			}
			return
		}
	}
	_ = tx.Respond(sip.NewResponseFromRequest(req, sip.StatusCallTransactionDoesNotExists, "Call/Transaction Does Not Exist", nil))
}

func (s *sipAppServer) handleCancel(req *sip.Request, tx sip.ServerTransaction) {
	_ = tx.Respond(sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil))
}

func (s *sipAppServer) runExtension(dialog *sipgo.DialogServerSession, rtpSess *rtpSession, ext, caller string) {
	defer func() {
		rtpSess.close()
		_ = dialog.Close()
	}()

	ctx := dialog.Context()
	// Give ACK and RTPengine a brief moment to settle media path.
	rtpSess.sendSilence(ctx, 120*time.Millisecond)
	if ctx.Err() != nil {
		return
	}

	switch ext {
	case "600":
		s.runEcho(ctx, rtpSess)
	case "601":
		s.runToneTest(ctx, rtpSess)
	case "602":
		s.runDTMFTest(ctx, rtpSess)
	case "603":
		s.runRadioGarden(ctx, rtpSess)
	case "604":
		s.runMilliwatt(ctx, rtpSess)
	case "605":
		s.runRecordAndPlayback(ctx, rtpSess, caller)
	default:
		// 606..609: short descending goodbye tones.
		rtpSess.playTone(ctx, 180*time.Millisecond, 0.35, 660)
		rtpSess.sendSilence(ctx, 60*time.Millisecond)
		rtpSess.playTone(ctx, 260*time.Millisecond, 0.35, 440)
	}

	if ctx.Err() == nil {
		byeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = dialog.Bye(byeCtx)
	}
}

// 600: Full RTP audio loopback.
func (s *sipAppServer) runEcho(ctx context.Context, rtpSess *rtpSession) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame, ok := <-rtpSess.audioIn:
			if !ok {
				return
			}
			if err := rtpSess.sendFrame(frame); err != nil {
				return
			}
		}
	}
}

// 601: 1000 Hz tone, 1s on / 1s off, for 10 seconds.
func (s *sipAppServer) runToneTest(ctx context.Context, rtpSess *rtpSession) {
	for i := 0; i < 5 && ctx.Err() == nil; i++ {
		rtpSess.playTone(ctx, time.Second, 0.45, 1000)
		rtpSess.sendSilence(ctx, time.Second)
	}
}

// 602: Beep, collect up to 8 DTMF digits (2s inter-digit, 10s total), play back as DTMF tones.
func (s *sipAppServer) runDTMFTest(ctx context.Context, rtpSess *rtpSession) {
	rtpSess.playTone(ctx, 250*time.Millisecond, 0.45, 1000)

	var digits []byte
	totalTimer := time.NewTimer(10 * time.Second)
	defer totalTimer.Stop()
	interTimer := time.NewTimer(10 * time.Second)
	defer interTimer.Stop()

	for len(digits) < 8 && ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-totalTimer.C:
			goto playback
		case <-interTimer.C:
			if len(digits) > 0 {
				goto playback
			}
			goto playback
		case d, ok := <-rtpSess.dtmfIn:
			if !ok {
				return
			}
			if d == '#' {
				goto playback
			}
			digits = append(digits, d)
			if !interTimer.Stop() {
				select {
				case <-interTimer.C:
				default:
				}
			}
			interTimer.Reset(2 * time.Second)
		}
	}

playback:
	if ctx.Err() != nil {
		return
	}
	rtpSess.sendSilence(ctx, 300*time.Millisecond)
	if len(digits) == 0 {
		rtpSess.playTone(ctx, 180*time.Millisecond, 0.4, 400)
		rtpSess.sendSilence(ctx, 100*time.Millisecond)
		rtpSess.playTone(ctx, 180*time.Millisecond, 0.4, 400)
		return
	}
	// Short confirmation chime followed by each collected digit as dual-tone DTMF.
	rtpSess.playTone(ctx, 120*time.Millisecond, 0.4, 1200)
	rtpSess.sendSilence(ctx, 200*time.Millisecond)
	for _, d := range digits {
		if ctx.Err() != nil {
			return
		}
		if freqs, ok := dtmfToneFreqs[d]; ok {
			rtpSess.playTone(ctx, 200*time.Millisecond, 0.45, freqs[0], freqs[1])
		} else {
			rtpSess.playTone(ctx, 200*time.Millisecond, 0.45, 800)
		}
		rtpSess.sendSilence(ctx, 120*time.Millisecond)
	}
}

// 603: Interactive Radio Garden directly over SIP/RTP (no chan_websocket).
func (s *sipAppServer) runRadioGarden(ctx context.Context, rtpSess *rtpSession) {
	profile, err := radioWSProfileFor(rtpSess.codec.name, rtpSess.codec.frameBytes)
	if err != nil {
		log.Printf("sipgo 603: unsupported codec %s: %v", rtpSess.codec.name, err)
		return
	}

	var (
		active        radioWSStream
		current       radioStation
		hasActive     bool
		digitBuf      string
		digitTimer    *time.Timer
		digitTimerCh  <-chan time.Time
	)

	stopDigitTimer := func() {
		if digitTimer != nil {
			digitTimer.Stop()
			digitTimer = nil
			digitTimerCh = nil
		}
	}
	defer stopDigitTimer()

	stopStream := func() {
		if hasActive && active.cancel != nil {
			active.cancel()
		}
		active = radioWSStream{}
		hasActive = false
	}
	defer stopStream()

	startStation := func(st radioStation) {
		stopStream()
		current = st
		active = s.app.startRadioWSStream(ctx, st, profile, 25)
		hasActive = true
		log.Printf("sipgo 603: tuning station %d (%s) codec=%s", st.ID, st.Title, profile.format)
	}

	tuneDefault := func() {
		qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		st, err := s.app.defaultRadio(qCtx)
		if err != nil {
			log.Printf("sipgo 603: default radio lookup failed: %v", err)
			return
		}
		startStation(st)
	}

	tuneByDigits := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return
		}
		qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		st, err := s.app.radioByID(qCtx, id)
		if err != nil {
			log.Printf("sipgo 603: radio ID %d not found: %v", id, err)
			rtpSess.playTone(ctx, 150*time.Millisecond, 0.35, 420)
			return
		}
		if hasActive && current.ID == st.ID {
			return
		}
		startStation(st)
	}

	tuneDefault()

	silence := make([]byte, rtpSess.codec.frameBytes)
	for i := range silence {
		silence[i] = rtpSess.codec.silence
	}

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-rtpSess.dtmfIn:
			if !ok {
				return
			}
			switch {
			case d == '*':
				stopDigitTimer()
				digitBuf = ""
				tuneDefault()
			case d == '#':
				stopDigitTimer()
				sel := digitBuf
				digitBuf = ""
				tuneByDigits(sel)
			case d >= '0' && d <= '9':
				if len(digitBuf) < 6 {
					digitBuf += string(d)
				}
				stopDigitTimer()
				digitTimer = time.NewTimer(1500 * time.Millisecond)
				digitTimerCh = digitTimer.C
			}
		case <-digitTimerCh:
			stopDigitTimer()
			sel := digitBuf
			digitBuf = ""
			tuneByDigits(sel)
		case <-ticker.C:
			if hasActive && active.frames != nil {
				select {
				case frame, ok := <-active.frames:
					if ok && len(frame) > 0 {
						_ = rtpSess.sendFrame(frame)
						continue
					}
					hasActive = false
				default:
				}
			}
			_ = rtpSess.sendFrame(silence)
		}
	}
}

// 604: 1004 Hz at 0 dBm0 for 10 seconds.
func (s *sipAppServer) runMilliwatt(ctx context.Context, rtpSess *rtpSession) {
	// ITU-T G.711 0 dBm0 digital milliwatt peak amplitude is 3.17 dB below full scale (~0.694).
	rtpSess.playTone(ctx, 10*time.Second, 0.694, 1004)
}

// 605: Wait 1s, beep, record 5s, beep, wait 500ms, play back, and save last 5 WAVs to disk.
func (s *sipAppServer) runRecordAndPlayback(ctx context.Context, rtpSess *rtpSession, caller string) {
	rtpSess.sendSilence(ctx, 600*time.Millisecond)
	if ctx.Err() != nil {
		return
	}
	// Start-of-recording beep.
	rtpSess.playTone(ctx, 250*time.Millisecond, 0.45, 1000)

	// Drain stale buffered audio frames before recording.
	for {
		select {
		case <-rtpSess.audioIn:
		default:
			goto record
		}
	}

record:
	var recorded [][]byte
	recTimer := time.NewTimer(5 * time.Second)
	defer recTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			goto saveOnly
		case <-recTimer.C:
			goto doneRecord
		case frame, ok := <-rtpSess.audioIn:
			if !ok {
				goto saveOnly
			}
			recorded = append(recorded, frame)
		}
	}

saveOnly:
	if len(recorded) > 0 {
		saveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.app.saveRecording605(saveCtx, caller, rtpSess.codec, recorded); err != nil {
			log.Printf("sipgo 605 save failed for %s: %v", caller, err)
		}
	}
	return

doneRecord:
	// Save recording asynchronously while playing it back to the caller.
	if len(recorded) > 0 {
		framesCopy := append([][]byte(nil), recorded...)
		codec := rtpSess.codec
		go func() {
			saveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.app.saveRecording605(saveCtx, caller, codec, framesCopy); err != nil {
				log.Printf("sipgo 605 save failed for %s: %v", caller, err)
			}
		}()
	}

	// End-of-recording beep + playback.
	rtpSess.playTone(ctx, 180*time.Millisecond, 0.4, 800)
	rtpSess.sendSilence(ctx, 500*time.Millisecond)
	rtpSess.playFrames(ctx, recorded)
	rtpSess.sendSilence(ctx, 300*time.Millisecond)
}

// originateTestCallViaSIP initiates an outbound SIP INVITE from 600 ("VoIP Test")
// through OpenSIPS to the user's phone, and runs Echo once answered.
func (s *sipAppServer) originateTestCallViaSIP(number string) error {
	_, osPortStr, err := net.SplitHostPort(s.app.cfg.OpenSIPSInternal)
	if err != nil {
		return fmt.Errorf("invalid VOIP_OPENSIPS_INTERNAL_ADDR: %w", err)
	}
	osPort, err := strconv.Atoi(osPortStr)
	if err != nil {
		return fmt.Errorf("invalid OpenSIPS port: %w", err)
	}

	rtpSess, err := newRTPSession(codecALaw, 101, nil)
	if err != nil {
		return fmt.Errorf("allocate RTP port: %w", err)
	}

	// OpenSIPS advertises sip.sirherobrine23.com.br as its Docker alias on
	// sh23_services (10.4.0.21) and uses usrloc with use_domain=1.
	recipient := sip.Uri{
		User: number,
		Host: s.app.cfg.SIPDomain,
		Port: osPort,
	}
	offerSDP := buildSDPOffer(s.advertiseIP, rtpSess.localPort)
	fromParams := sip.NewParams()
	fromParams.Add("tag", sip.GenerateTagN(16))
	fromHdr := &sip.FromHeader{
		DisplayName: "VoIP Test",
		Address: sip.Uri{
			User: "600",
			Host: s.app.cfg.SIPDomain,
		},
		Params: fromParams,
	}
	contentType := sip.NewHeader("Content-Type", "application/sdp")

	go func() {
		defer rtpSess.close()

		dialCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		dialog, err := s.dialogUA.Invite(dialCtx, recipient, offerSDP, fromHdr, contentType)
		if err != nil {
			log.Printf("sipgo test-call INVITE to %s failed: %v", number, err)
			return
		}
		defer dialog.Close()

		if err := dialog.WaitAnswer(dialCtx, sipgo.AnswerOptions{}); err != nil {
			log.Printf("sipgo test-call to %s not answered: %v", number, err)
			return
		}

		media, err := parseRemoteSDP(dialog.InviteResponse.Body())
		if err != nil {
			log.Printf("sipgo test-call to %s bad answer SDP: %v", number, err)
			_ = dialog.Bye(context.Background())
			return
		}
		rtpSess.setRemote(media.remoteAddr, media.codec, media.dtmfPT)

		if err := dialog.Ack(dialCtx); err != nil {
			log.Printf("sipgo test-call ACK to %s failed: %v", number, err)
			return
		}

		s.clientDialogs.Store(dialog.ID, dialog)
		defer s.clientDialogs.Delete(dialog.ID)

		log.Printf("sipgo test-call answered by %s (codec=%s remote=%s)", number, media.codec.name, media.remoteAddr)
		rtpSess.start()
		s.runEcho(dialog.Context(), rtpSess)
	}()

	return nil
}
