package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseRemoteSDPAndAnswer(t *testing.T) {
	offer := buildSDPOffer("10.4.0.21", 23456)
	m, err := parseRemoteSDP(offer)
	if err != nil {
		t.Fatalf("parseRemoteSDP failed: %v", err)
	}
	if m.remoteAddr.IP.String() != "10.4.0.21" || m.remoteAddr.Port != 23456 {
		t.Fatalf("unexpected remote addr: %v", m.remoteAddr)
	}
	if m.codec.name != "g722" || m.codec.pt != 9 {
		t.Fatalf("expected g722 (pt=9), got %+v", m.codec)
	}
	if m.dtmfPT != 101 {
		t.Fatalf("expected dtmfPT=101, got %d", m.dtmfPT)
	}

	ans := buildSDPAnswer("10.4.0.26", 34567, m.codec, m.dtmfPT)
	m2, err := parseRemoteSDP(ans)
	if err != nil {
		t.Fatalf("parseRemoteSDP(answer) failed: %v", err)
	}
	if m2.codec.name != "g722" || m2.dtmfPT != 101 || m2.remoteAddr.Port != 34567 {
		t.Fatalf("unexpected parsed answer: %+v", m2)
	}
}

func TestG711AndRecordingsPruning(t *testing.T) {
	pcm := generateSinePCM(8000, 100*time.Millisecond, 0.5, 1000)
	if len(pcm) != 800 {
		t.Fatalf("expected 800 samples, got %d", len(pcm))
	}

	for _, c := range []audioCodec{codecULaw, codecALaw} {
		enc, err := encodePCM16(context.Background(), pcm, c)
		if err != nil {
			t.Fatalf("encode %s: %v", c.name, err)
		}
		if len(enc) != len(pcm) {
			t.Fatalf("%s encoded len=%d, want %d", c.name, len(enc), len(pcm))
		}
		wav, err := decodeToWAV(context.Background(), enc, c)
		if err != nil {
			t.Fatalf("decodeToWAV %s: %v", c.name, err)
		}
		if !bytes.HasPrefix(wav, []byte("RIFF")) || len(wav) != 44+len(pcm)*2 {
			t.Fatalf("invalid WAV for %s: len=%d", c.name, len(wav))
		}
	}

	tmpDir := t.TempDir()
	numDir := filepath.Join(tmpDir, "1100000000101")
	if err := os.MkdirAll(numDir, 0o750); err != nil {
		t.Fatal(err)
	}
	names := []string{
		"20261230-100001-alaw.wav",
		"20261230-100002-alaw.wav",
		"20261230-100003-alaw.wav",
		"20261230-100004-alaw.wav",
		"20261230-100005-alaw.wav",
		"20261230-100006-alaw.wav",
		"20261230-100007-alaw.wav",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(numDir, n), []byte("RIFF"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	pruneRecordingsDir(numDir, maxRecordingsPerNumber)
	entries, err := os.ReadDir(numDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxRecordingsPerNumber {
		t.Fatalf("expected %d recordings after prune, got %d", maxRecordingsPerNumber, len(entries))
	}
	if entries[0].Name() != "20261230-100003-alaw.wav" {
		t.Fatalf("expected oldest kept to be 100003, got %s", entries[0].Name())
	}
}
