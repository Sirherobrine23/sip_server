package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const maxRecordingsPerNumber = 5

var (
	validRecordingNumberRe = regexp.MustCompile(`^[0-9]{2,20}$`)
	validRecordingFileRe   = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[a-z0-9]{2,8}\.wav$`)
)

type recordingEntry struct {
	Number    string
	Filename  string
	Codec     string
	CreatedAt string
	SizeKB    string
}

func (a *app) saveRecording605(ctx context.Context, callerNumber string, codec audioCodec, frames [][]byte) error {
	if a.cfg.RecordingsDir == "" || !validRecordingNumberRe.MatchString(callerNumber) || len(frames) == 0 {
		return nil
	}
	var total int
	for _, f := range frames {
		total += len(f)
	}
	raw := make([]byte, 0, total)
	for _, f := range frames {
		raw = append(raw, f...)
	}

	wav, err := decodeToWAV(ctx, raw, codec)
	if err != nil {
		return err
	}

	dir := filepath.Join(a.cfg.RecordingsDir, callerNumber)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create recordings dir: %w", err)
	}

	name := fmt.Sprintf("%s-%s.wav", time.Now().UTC().Format("20060102-150405"), codec.name)
	target := filepath.Join(dir, name)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, wav, 0o640); err != nil {
		return fmt.Errorf("write recording: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename recording: %w", err)
	}

	pruneRecordingsDir(dir, maxRecordingsPerNumber)
	log.Printf("605 recording saved: %s/%s (%d bytes)", callerNumber, name, len(wav))
	return nil
}

func pruneRecordingsDir(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && validRecordingFileRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for i := keep; i < len(names); i++ {
		_ = os.Remove(filepath.Join(dir, names[i]))
	}
}

func (a *app) listUserRecordings(numbers []numberRow) []recordingEntry {
	if a.cfg.RecordingsDir == "" || len(numbers) == 0 {
		return nil
	}
	var all []recordingEntry
	for _, n := range numbers {
		if !validRecordingNumberRe.MatchString(n.Number) {
			continue
		}
		dir := filepath.Join(a.cfg.RecordingsDir, n.Number)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && validRecordingFileRe.MatchString(e.Name()) {
				names = append(names, e.Name())
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		if len(names) > maxRecordingsPerNumber {
			names = names[:maxRecordingsPerNumber]
		}
		for _, name := range names {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			rec := parseRecordingMeta(n.Number, name, info.Size())
			all = append(all, rec)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].Filename > all[j].Filename
	})
	return all
}

func parseRecordingMeta(number, filename string, size int64) recordingEntry {
	// Format: YYYYMMDD-HHMMSS-<codec>.wav
	stem := strings.TrimSuffix(filename, ".wav")
	parts := strings.Split(stem, "-")
	created := stem
	codec := ""
	if len(parts) >= 3 {
		if t, err := time.Parse("20060102-150405", parts[0]+"-"+parts[1]); err == nil {
			created = t.UTC().Format("2006-01-02 15:04:05 UTC")
		}
		codec = strings.ToUpper(parts[2])
	}
	return recordingEntry{
		Number:    number,
		Filename:  filename,
		Codec:     codec,
		CreatedAt: created,
		SizeKB:    fmt.Sprintf("%.1f KB", float64(size)/1024.0),
	}
}

func (a *app) userOwnsNumberString(ctx context.Context, s session, number string) bool {
	if s.IsAdmin {
		return true
	}
	var exists bool
	err := a.voip.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM voip_numbers WHERE number=$1 AND gitea_user_id=$2)`, number, s.UserID).Scan(&exists)
	return err == nil && exists
}

func (a *app) serveRecording(w http.ResponseWriter, r *http.Request, s session) {
	number := r.PathValue("number")
	file := r.PathValue("file")
	if !validRecordingNumberRe.MatchString(number) || !validRecordingFileRe.MatchString(file) {
		http.Error(w, "invalid recording path", http.StatusBadRequest)
		return
	}
	if !a.userOwnsNumberString(r.Context(), s, number) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	fullPath := filepath.Join(a.cfg.RecordingsDir, number, file)
	if _, err := os.Stat(fullPath); err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="605-%s-%s"`, number, file))
	}
	http.ServeFile(w, r, fullPath)
}

func (a *app) deleteRecording(w http.ResponseWriter, r *http.Request, s session) {
	number := r.PathValue("number")
	file := r.PathValue("file")
	if !validRecordingNumberRe.MatchString(number) || !validRecordingFileRe.MatchString(file) {
		http.Error(w, "invalid recording path", http.StatusBadRequest)
		return
	}
	if !a.userOwnsNumberString(r.Context(), s, number) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	fullPath := filepath.Join(a.cfg.RecordingsDir, number, file)
	_ = os.Remove(fullPath)
	a.audit(r.Context(), s.UserID, "recording.delete", number, s.UserID, r, map[string]any{"file": file})
	_, t := textFor(r)
	http.Redirect(w, r, "/?message="+url.QueryEscape(t["recording_deleted"]), http.StatusSeeOther)
}
