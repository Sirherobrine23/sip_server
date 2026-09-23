package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type radioStation struct {
	ID          int64  `json:"id"`
	GardenID    string `json:"garden_id,omitempty"`
	Title       string `json:"title"`
	Subtitle    string `json:"subtitle"`
	Enabled     bool   `json:"enabled"`
	Default     bool   `json:"default"`
	SourceQuery string `json:"-"`
}

type radiosData struct {
	Session session
	Lang    string
	T       map[string]string
	Radios  []radioStation
	Query   string
}

type radioAdminData struct {
	Session     session
	Lang        string
	T           map[string]string
	Radios      []radioStation
	Message     string
	Query       string
	Candidates  []radioCandidate
	SearchError string
}

type radioGardenChannelPage struct {
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
	Place struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"place"`
	Country struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"country"`
}

type radioGardenSearchResponse struct {
	Hits struct {
		Hits []struct {
			Source struct {
				// Older Radio Garden search responses exposed channel metadata
				// directly in _source. Current responses keep the same type but
				// put the channel object under _source.page. Keep both layouts so
				// the lab does not depend on one undocumented API revision.
				Code     string                  `json:"code"`
				Subtitle string                  `json:"subtitle"`
				Title    string                  `json:"title"`
				Type     string                  `json:"type"`
				URL      string                  `json:"url"`
				Page     *radioGardenChannelPage `json:"page"`
			} `json:"_source"`
		} `json:"hits"`
	} `json:"hits"`
}

type radioCandidate struct {
	GardenID string `json:"garden_id"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	LocalID  int64  `json:"local_id,omitempty"`
}

const (
	radioSearchCacheTTL      = 10 * time.Minute
	radioSearchNegativeTTL   = 90 * time.Second
	radioSearchMinInterval   = 1 * time.Second
	radioSearchCacheMaxItems = 256
)

type radioSearchCacheEntry struct {
	results []radioCandidate
	errText string
	expires time.Time
}

type radioSearchCall struct {
	done    chan struct{}
	results []radioCandidate
	err     error
}

type radioSearchState struct {
	mu          sync.Mutex
	cache       map[string]radioSearchCacheEntry
	inflight    map[string]*radioSearchCall
	upstreamMu  sync.Mutex
	lastRequest time.Time
}

var rgSearchState = radioSearchState{
	cache:    make(map[string]radioSearchCacheEntry),
	inflight: make(map[string]*radioSearchCall),
}

func normalizeRadioSearchQuery(query string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(query)), " "))
}

func cloneRadioCandidates(in []radioCandidate, limit int) []radioCandidate {
	if limit <= 0 || limit > len(in) {
		limit = len(in)
	}
	out := make([]radioCandidate, limit)
	copy(out, in[:limit])
	return out
}

// searchRadioGardenCached coalesces identical concurrent searches, caches both
// positive and short-lived negative results, and globally spaces upstream calls.
// This lets the UI search as the user types without turning Radio Garden's
// undocumented API into a request-per-keystroke dependency.
func (a *app) searchRadioGardenCached(ctx context.Context, query string, limit int) ([]radioCandidate, error) {
	query = strings.TrimSpace(query)
	key := normalizeRadioSearchQuery(query)
	if key == "" {
		return nil, errors.New("empty search query")
	}
	if limit < 1 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	now := time.Now()
	rgSearchState.mu.Lock()
	if entry, ok := rgSearchState.cache[key]; ok && now.Before(entry.expires) {
		rgSearchState.mu.Unlock()
		if entry.errText != "" {
			return nil, errors.New(entry.errText)
		}
		return cloneRadioCandidates(entry.results, limit), nil
	}
	if call, ok := rgSearchState.inflight[key]; ok {
		rgSearchState.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			return cloneRadioCandidates(call.results, limit), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &radioSearchCall{done: make(chan struct{})}
	rgSearchState.inflight[key] = call
	rgSearchState.mu.Unlock()

	// Serialize upstream searches and leave a minimum gap between them. The
	// cache and inflight coalescing happen before this lock, so repeated typing
	// of the same query almost never reaches this point.
	rgSearchState.upstreamMu.Lock()
	wait := time.Until(rgSearchState.lastRequest.Add(radioSearchMinInterval))
	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			rgSearchState.upstreamMu.Unlock()
			rgSearchState.mu.Lock()
			call.err = ctx.Err()
			delete(rgSearchState.inflight, key)
			close(call.done)
			rgSearchState.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	results, err := a.searchRadioGarden(ctx, query, 50)
	rgSearchState.lastRequest = time.Now()
	rgSearchState.upstreamMu.Unlock()

	rgSearchState.mu.Lock()
	call.results = cloneRadioCandidates(results, len(results))
	call.err = err
	ttl := radioSearchCacheTTL
	errText := ""
	if err != nil {
		ttl = radioSearchNegativeTTL
		errText = err.Error()
	}
	cacheResult := err == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded))
	if cacheResult {
		rgSearchState.cache[key] = radioSearchCacheEntry{
			results: cloneRadioCandidates(results, len(results)),
			errText: errText,
			expires: time.Now().Add(ttl),
		}
	}
	if len(rgSearchState.cache) > radioSearchCacheMaxItems {
		for cacheKey, entry := range rgSearchState.cache {
			if time.Now().After(entry.expires) {
				delete(rgSearchState.cache, cacheKey)
			}
		}
		if len(rgSearchState.cache) > radioSearchCacheMaxItems {
			// The cache is deliberately tiny; removing an arbitrary entry is
			// enough to keep it bounded without another LRU dependency.
			for cacheKey := range rgSearchState.cache {
				if cacheKey != key {
					delete(rgSearchState.cache, cacheKey)
					break
				}
			}
		}
	}
	delete(rgSearchState.inflight, key)
	close(call.done)
	rgSearchState.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return cloneRadioCandidates(results, limit), nil
}

func validGardenID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func gardenIDFromURL(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return ""
	}
	idx := strings.LastIndexByte(raw, '/')
	if idx >= 0 {
		raw = raw[idx+1:]
	}
	if !validGardenID(raw) {
		return ""
	}
	return raw
}

func (a *app) searchRadioGarden(ctx context.Context, query string, limit int) ([]radioCandidate, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("empty search query")
	}
	if limit < 1 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	base := strings.TrimRight(a.cfg.RadioGardenAPIBase, "/")
	reqURL := base + "/search?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", a.cfg.RadioGardenUserAgent)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("Radio Garden search returned %s", resp.Status)
	}
	var body radioGardenSearchResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	out := make([]radioCandidate, 0, limit)
	for _, hit := range body.Hits.Hits {
		if hit.Source.Type != "channel" {
			continue
		}

		rawURL := hit.Source.URL
		title := strings.TrimSpace(hit.Source.Title)
		subtitle := strings.TrimSpace(hit.Source.Subtitle)

		// Radio Garden changed /api/search from the legacy
		// _source.{title,subtitle,url} layout to _source.page. Prefer the
		// current page object when present, while retaining compatibility
		// with the old response.
		if page := hit.Source.Page; page != nil {
			if page.Type != "" && page.Type != "channel" {
				continue
			}
			if strings.TrimSpace(page.URL) != "" {
				rawURL = page.URL
			}
			if strings.TrimSpace(page.Title) != "" {
				title = strings.TrimSpace(page.Title)
			}
			if subtitle == "" {
				place := strings.TrimSpace(page.Place.Title)
				country := strings.TrimSpace(page.Country.Title)
				switch {
				case place != "" && country != "" && !strings.EqualFold(place, country):
					subtitle = place + ", " + country
				case place != "":
					subtitle = place
				case country != "":
					subtitle = country
				}
			}
		}

		gardenID := gardenIDFromURL(rawURL)
		if gardenID == "" || seen[gardenID] {
			continue
		}
		seen[gardenID] = true
		if title == "" {
			title = gardenID
		}
		out = append(out, radioCandidate{
			GardenID: gardenID,
			Title:    title,
			Subtitle: subtitle,
		})
		if len(out) >= limit {
			break
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no Radio Garden channels found (search hits=%d)", len(body.Hits.Hits))
	}
	return out, nil
}

func (a *app) importRadioSearch(ctx context.Context, query string, limit int) (int, error) {
	candidates, err := a.searchRadioGarden(ctx, query, limit)
	if err != nil {
		return 0, err
	}
	tx, err := a.voip.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	count := 0
	for _, c := range candidates {
		if _, err := tx.Exec(ctx, `
			INSERT INTO radio_stations(garden_id,title,subtitle,source_query,updated_at)
			VALUES($1,$2,$3,$4,now())
			ON CONFLICT(garden_id) DO UPDATE SET
				title=excluded.title,
				subtitle=excluded.subtitle,
				source_query=excluded.source_query,
				updated_at=now()`, c.GardenID, c.Title, c.Subtitle, query); err != nil {
			return 0, err
		}
		count++
	}
	// Keep exactly one enabled default. On a new installation, the first imported
	// station becomes the default. Existing choices are left untouched.
	if _, err := tx.Exec(ctx, `
		UPDATE radio_stations SET is_default=true,updated_at=now()
		WHERE id=(SELECT id FROM radio_stations WHERE enabled ORDER BY id LIMIT 1)
		  AND NOT EXISTS(SELECT 1 FROM radio_stations WHERE enabled AND is_default)`); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return count, nil
}

func (a *app) ensureRadioCatalog(ctx context.Context) error {
	var count int
	if err := a.voip.QueryRow(ctx, `SELECT count(*) FROM radio_stations`).Scan(&count); err != nil {
		return err
	}
	if count == 0 && strings.TrimSpace(a.cfg.RadioGardenSeedQuery) != "" {
		seedCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if _, err := a.importRadioSearch(seedCtx, a.cfg.RadioGardenSeedQuery, 1); err != nil {
			return fmt.Errorf("seed %q: %w", a.cfg.RadioGardenSeedQuery, err)
		}
	}
	return a.ensureRadioDefault(ctx)
}

func (a *app) ensureRadioDefault(ctx context.Context) error {
	tx, err := a.voip.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// If the default was disabled or deleted, clear it and promote the first
	// enabled station. The partial unique index guarantees there can be only one.
	if _, err := tx.Exec(ctx, `UPDATE radio_stations SET is_default=false,updated_at=now() WHERE is_default AND NOT enabled`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE radio_stations SET is_default=true,updated_at=now()
		WHERE id=(SELECT id FROM radio_stations WHERE enabled ORDER BY id LIMIT 1)
		  AND NOT EXISTS(SELECT 1 FROM radio_stations WHERE enabled AND is_default)`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (a *app) listRadios(ctx context.Context, includeDisabled bool) ([]radioStation, error) {
	q := `SELECT id,garden_id,title,subtitle,enabled,is_default,source_query FROM radio_stations`
	if !includeDisabled {
		q += ` WHERE enabled`
	}
	q += ` ORDER BY is_default DESC,id`
	rows, err := a.voip.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []radioStation
	for rows.Next() {
		var r radioStation
		if err := rows.Scan(&r.ID, &r.GardenID, &r.Title, &r.Subtitle, &r.Enabled, &r.Default, &r.SourceQuery); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (a *app) defaultRadio(ctx context.Context) (radioStation, error) {
	var r radioStation
	err := a.voip.QueryRow(ctx, `
		SELECT id,garden_id,title,subtitle,enabled,is_default,source_query
		FROM radio_stations WHERE enabled ORDER BY is_default DESC,id LIMIT 1`).Scan(
		&r.ID, &r.GardenID, &r.Title, &r.Subtitle, &r.Enabled, &r.Default, &r.SourceQuery)
	return r, err
}

func (a *app) radioByID(ctx context.Context, id int64) (radioStation, error) {
	var r radioStation
	err := a.voip.QueryRow(ctx, `
		SELECT id,garden_id,title,subtitle,enabled,is_default,source_query
		FROM radio_stations WHERE id=$1 AND enabled`, id).Scan(
		&r.ID, &r.GardenID, &r.Title, &r.Subtitle, &r.Enabled, &r.Default, &r.SourceQuery)
	return r, err
}

func filterRadios(radios []radioStation, query string) []radioStation {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return radios
	}
	out := make([]radioStation, 0, len(radios))
	for _, station := range radios {
		haystack := strings.ToLower(station.Title + "\n" + station.Subtitle + "\n" + station.GardenID + "\n" + strconv.FormatInt(station.ID, 10))
		if strings.Contains(haystack, query) {
			out = append(out, station)
		}
	}
	return out
}

func (a *app) radiosPage(w http.ResponseWriter, r *http.Request, s session) {
	radios, err := a.listRadios(r.Context(), false)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	lang, t := textFor(r)
	if err := a.templates.ExecuteTemplate(w, "radios.html", radiosData{Session: s, Lang: lang, T: t, Radios: radios, Query: query}); err != nil {
		log.Printf("radios template: %v", err)
	}
}

func (a *app) radiosAPI(w http.ResponseWriter, r *http.Request, s session) {
	radios, err := a.listRadios(r.Context(), false)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"radios": radios})
}

func (a *app) radioAdminPage(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	radios, err := a.listRadios(r.Context(), true)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	lang, t := textFor(r)
	if err := a.templates.ExecuteTemplate(w, "radio-admin.html", radioAdminData{
		Session: s, Lang: lang, T: t, Radios: radios, Message: r.URL.Query().Get("message"),
		Query: query,
	}); err != nil {
		log.Printf("radio admin template: %v", err)
	}
}

func (a *app) radioAdminSearchAPI(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(query)) < 3 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []radioCandidate{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	candidates, err := a.searchRadioGardenCached(ctx, query, 25)
	if err == nil {
		radios, listErr := a.listRadios(ctx, true)
		if listErr != nil {
			err = listErr
		} else {
			localIDs := make(map[string]int64, len(radios))
			for _, station := range radios {
				localIDs[station.GardenID] = station.ID
			}
			for i := range candidates {
				candidates[i].LocalID = localIDs[candidates[i].GardenID]
			}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []radioCandidate{}, "error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"candidates": candidates})
}

func trimRadioField(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) > max {
		value = value[:max]
	}
	return value
}

func (a *app) radioAdminAdd(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	gardenID := trimRadioField(r.FormValue("garden_id"), 64)
	if !validGardenID(gardenID) {
		http.Error(w, "invalid Radio Garden id", http.StatusBadRequest)
		return
	}
	title := trimRadioField(r.FormValue("title"), 256)
	if title == "" {
		title = gardenID
	}
	subtitle := trimRadioField(r.FormValue("subtitle"), 512)
	query := trimRadioField(r.FormValue("source_query"), 256)

	var localID int64
	err := a.voip.QueryRow(r.Context(), `
		INSERT INTO radio_stations(garden_id,title,subtitle,source_query,updated_at)
		VALUES($1,$2,$3,$4,now())
		ON CONFLICT(garden_id) DO UPDATE SET
			title=excluded.title,
			subtitle=excluded.subtitle,
			source_query=excluded.source_query,
			updated_at=now()
		RETURNING id`, gardenID, title, subtitle, query).Scan(&localID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if err := a.ensureRadioDefault(r.Context()); err != nil {
		log.Printf("radio default reconcile: %v", err)
	}
	a.audit(r.Context(), s.UserID, "radio.add", "", 0, r, map[string]any{
		"radio_id": localID, "garden_id": gardenID, "query": query,
	})

	path := "/admin/radios?message=" + url.QueryEscape(fmt.Sprintf("radio added as local ID %d", localID))
	if query != "" {
		path += "&q=" + url.QueryEscape(query)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (a *app) radioAdminImport(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	query := strings.TrimSpace(r.FormValue("query"))
	limit, _ := strconv.Atoi(r.FormValue("limit"))
	if limit < 1 || limit > 50 {
		limit = 10
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	count, err := a.importRadioSearch(ctx, query, limit)
	if err != nil {
		http.Redirect(w, r, "/admin/radios?message="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	a.audit(r.Context(), s.UserID, "radio.import", "", 0, r, map[string]any{"query": query, "count": count})
	http.Redirect(w, r, "/admin/radios?message="+url.QueryEscape(fmt.Sprintf("%d radio(s) imported", count)), http.StatusSeeOther)
}

func (a *app) parseRadioPathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (a *app) radioAdminDefault(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id, err := a.parseRadioPathID(r)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	tx, err := a.voip.Begin(r.Context())
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	defer tx.Rollback(r.Context())
	var enabled bool
	if err := tx.QueryRow(r.Context(), `SELECT enabled FROM radio_stations WHERE id=$1 FOR UPDATE`, id).Scan(&enabled); err != nil || !enabled {
		http.Error(w, "radio not found or disabled", 404)
		return
	}
	if _, err := tx.Exec(r.Context(), `UPDATE radio_stations SET is_default=false,updated_at=now() WHERE is_default`); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if _, err := tx.Exec(r.Context(), `UPDATE radio_stations SET is_default=true,updated_at=now() WHERE id=$1`, id); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	a.audit(r.Context(), s.UserID, "radio.default", "", 0, r, map[string]any{"radio_id": id})
	http.Redirect(w, r, "/admin/radios", http.StatusSeeOther)
}

func (a *app) radioAdminToggle(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id, err := a.parseRadioPathID(r)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	var enabled bool
	if err := a.voip.QueryRow(r.Context(), `UPDATE radio_stations SET enabled=NOT enabled,updated_at=now() WHERE id=$1 RETURNING enabled`, id).Scan(&enabled); err != nil {
		http.Error(w, "radio not found", 404)
		return
	}
	if err := a.ensureRadioDefault(r.Context()); err != nil {
		log.Printf("radio default reconcile: %v", err)
	}
	a.audit(r.Context(), s.UserID, "radio.toggle", "", 0, r, map[string]any{"radio_id": id, "enabled": enabled})
	http.Redirect(w, r, "/admin/radios", http.StatusSeeOther)
}

func (a *app) radioAdminDelete(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id, err := a.parseRadioPathID(r)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	if tag, err := a.voip.Exec(r.Context(), `DELETE FROM radio_stations WHERE id=$1`, id); err != nil || tag.RowsAffected() == 0 {
		http.Error(w, "radio not found", 404)
		return
	}
	if err := a.ensureRadioDefault(r.Context()); err != nil {
		log.Printf("radio default reconcile: %v", err)
	}
	a.audit(r.Context(), s.UserID, "radio.delete", "", 0, r, map[string]any{"radio_id": id})
	http.Redirect(w, r, "/admin/radios", http.StatusSeeOther)
}

// AudioSocket framing: 1 byte type + 2 byte big-endian payload length.
func readAudioSocketFrame(r io.Reader) (byte, []byte, error) {
	var header [3]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint16(header[1:]))
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return header[0], payload, nil
}

func writeAudioSocketFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > 65535 {
		return errors.New("AudioSocket payload too large")
	}
	var header [3]byte
	header[0] = kind
	binary.BigEndian.PutUint16(header[1:], uint16(len(payload)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

const (
	radioPCMFrameBytes      = 320 // 20 ms of 8 kHz, 16-bit mono PCM
	radioPCMFramePeriod     = 20 * time.Millisecond
	radioPCMPrebufferFrames = 75  // 1.5 s; absorbs bursty Icecast/Shoutcast delivery
	radioPCMQueueFrames     = 300 // 6 s hard bound; ffmpeg blocks when the queue is full
)

type radioPCMFrame struct {
	generation uint64
	data       []byte
}

func (a *app) radioListenURL(st radioStation) string {
	return strings.TrimRight(a.cfg.RadioGardenAPIBase, "/") + "/ara/content/listen/" + url.PathEscape(st.GardenID) + "/channel.mp3"
}

func (a *app) runRadioFFmpeg(ctx context.Context, st radioStation, generation uint64, out chan<- radioPCMFrame) {
	listenURL := a.radioListenURL(st)
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-nostdin", "-hide_banner", "-loglevel", "error",
			"-user_agent", a.cfg.RadioGardenUserAgent,
			"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5",
			"-i", listenURL,
			"-vn", "-ac", "1", "-ar", "8000", "-acodec", "pcm_s16le", "-f", "s16le", "pipe:1")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			log.Printf("radio %d ffmpeg stdout: %v", st.ID, err)
			return
		}
		stderr, _ := cmd.StderrPipe()
		if err := cmd.Start(); err != nil {
			log.Printf("radio %d ffmpeg start: %v", st.ID, err)
			return
		}
		go func() {
			if stderr != nil {
				s := bufio.NewScanner(io.LimitReader(stderr, 64<<10))
				for s.Scan() {
					if ctx.Err() == nil {
						log.Printf("radio %d ffmpeg: %s", st.ID, s.Text())
					}
				}
			}
		}()
		for ctx.Err() == nil {
			buf := make([]byte, radioPCMFrameBytes)
			n, err := io.ReadFull(stdout, buf)
			if n > 0 {
				if n < len(buf) {
					buf = buf[:n]
				}
				select {
				case out <- radioPCMFrame{generation: generation, data: buf}:
				case <-ctx.Done():
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					return
				}
			}
			if err != nil {
				break
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if ctx.Err() != nil {
			return
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func formatAudioSocketUUID(raw []byte) string {
	if len(raw) != 16 {
		return hex.EncodeToString(raw)
	}
	h := hex.EncodeToString(raw)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (a *app) handleAudioSocket(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	kind, payload, err := readAudioSocketFrame(conn)
	if err != nil || kind != 0x01 || len(payload) != 16 {
		log.Printf("radio AudioSocket: invalid initial UUID frame from %s", conn.RemoteAddr())
		return
	}
	callID := formatAudioSocketUUID(payload)
	_ = conn.SetDeadline(time.Time{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	current, err := a.defaultRadio(ctx)
	if err != nil {
		log.Printf("radio AudioSocket %s: no default radio: %v", callID, err)
		return
	}

	dtmfCh := make(chan byte, 16)
	readErrCh := make(chan error, 1)
	go func() {
		for {
			kind, payload, err := readAudioSocketFrame(conn)
			if err != nil {
				readErrCh <- err
				return
			}
			switch kind {
			case 0x00:
				readErrCh <- io.EOF
				return
			case 0x03:
				if len(payload) == 1 {
					select {
					case dtmfCh <- payload[0]:
					default:
					}
				}
			}
		}
	}()

	pcmCh := make(chan radioPCMFrame, radioPCMQueueFrames)
	generation := uint64(1)
	streamCtx, streamCancel := context.WithCancel(ctx)
	go a.runRadioFFmpeg(streamCtx, current, generation, pcmCh)
	log.Printf("radio AudioSocket %s: start id=%d title=%q prebuffer=%s",
		callID, current.ID, current.Title, time.Duration(radioPCMPrebufferFrames)*radioPCMFramePeriod)

	// AudioSocket does not provide a playback clock or jitter buffer for media
	// received from the TCP peer.  Radio streams, on the other hand, commonly
	// arrive from Icecast/Shoutcast in ~0.5-2 s bursts.  Always write exactly
	// one 20 ms PCM frame every 20 ms and keep a small decoded-audio prebuffer.
	// While initially filling (or recovering from an underrun), send PCM silence
	// so app_audiosocket stays active and the caller hears a clean gap rather
	// than a burst/stutter.
	playTicker := time.NewTicker(radioPCMFramePeriod)
	defer playTicker.Stop()
	silence := make([]byte, radioPCMFrameBytes)
	buffering := true
	underruns := uint64(0)

	var digits string
	var digitTimer *time.Timer
	var digitTimerC <-chan time.Time
	resetDigitTimer := func() {
		if digitTimer == nil {
			digitTimer = time.NewTimer(1500 * time.Millisecond)
		} else {
			if !digitTimer.Stop() {
				select {
				case <-digitTimer.C:
				default:
				}
			}
			digitTimer.Reset(1500 * time.Millisecond)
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
	defer func() {
		clearDigitTimer()
		streamCancel()
	}()

	drainPCM := func() {
		for {
			select {
			case <-pcmCh:
			default:
				return
			}
		}
	}

	nextPCM := func() ([]byte, bool) {
		for {
			select {
			case pkt := <-pcmCh:
				if pkt.generation != generation || len(pkt.data) != radioPCMFrameBytes {
					continue
				}
				return pkt.data, true
			default:
				return nil, false
			}
		}
	}

	switchTo := func(id int64) {
		var next radioStation
		var err error
		if id == 0 {
			next, err = a.defaultRadio(ctx)
		} else {
			next, err = a.radioByID(ctx, id)
		}
		if err != nil {
			log.Printf("radio AudioSocket %s: unknown/disabled id=%d", callID, id)
			return
		}
		streamCancel()
		generation++
		drainPCM()
		buffering = true
		current = next
		streamCtx, streamCancel = context.WithCancel(ctx)
		go a.runRadioFFmpeg(streamCtx, current, generation, pcmCh)
		log.Printf("radio AudioSocket %s: switch id=%d title=%q", callID, current.ID, current.Title)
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
			log.Printf("radio AudioSocket %s: invalid radio id %q", callID, raw)
			return
		}
		switchTo(id)
	}

	for {
		select {
		case <-playTicker.C:
			payload := silence

			if buffering && len(pcmCh) >= radioPCMPrebufferFrames {
				buffering = false
				log.Printf("radio AudioSocket %s: playback ready id=%d buffered=%dms",
					callID, current.ID, len(pcmCh)*int(radioPCMFramePeriod/time.Millisecond))
			}

			if !buffering {
				if pcm, ok := nextPCM(); ok {
					payload = pcm
				} else {
					underruns++
					buffering = true
					log.Printf("radio AudioSocket %s: playback underrun id=%d count=%d; rebuffering",
						callID, current.ID, underruns)
				}
			}

			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := writeAudioSocketFrame(conn, 0x10, payload); err != nil {
				return
			}
			_ = conn.SetWriteDeadline(time.Time{})
		case digit := <-dtmfCh:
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
		case <-digitTimerC:
			commitDigits()
		case <-readErrCh:
			return
		case <-ctx.Done():
			return
		}
	}
}

func parseCIDRList(raw string) ([]*net.IPNet, error) {
	parts := strings.Split(raw, ",")
	nets := make([]*net.IPNet, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		_, network, err := net.ParseCIDR(part)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", part, err)
		}
		nets = append(nets, network)
	}
	if len(nets) == 0 {
		return nil, errors.New("empty CIDR list")
	}
	return nets, nil
}

func ipAllowed(ip net.IP, allowed []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, network := range allowed {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (a *app) serveAudioSocket(ln net.Listener) error {
	allowed, err := parseCIDRList(a.cfg.RadioAudioAllowedCIDR)
	if err != nil {
		return fmt.Errorf("invalid VOIP_RADIO_AUDIO_ALLOWED_CIDR: %w", err)
	}
	allowedText := make([]string, 0, len(allowed))
	for _, network := range allowed {
		allowedText = append(allowedText, network.String())
	}
	log.Printf("radio AudioSocket listening on %s, allowed=%s", ln.Addr(), strings.Join(allowedText, ","))
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
		if err != nil || !ipAllowed(net.ParseIP(host), allowed) {
			log.Printf("radio AudioSocket rejected peer %s", conn.RemoteAddr())
			_ = conn.Close()
			continue
		}
		go a.handleAudioSocket(conn)
	}
}
