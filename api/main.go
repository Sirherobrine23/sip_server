package main

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type config struct {
	Listen            string
	WebBaseURL        string
	GiteaPublicURL    string
	GiteaInternalURL  string
	OAuthClientID     string
	OAuthClientSecret string
	VoIPDatabaseURL   string
	GiteaDatabaseURL  string
	SIPDomain         string
	NumberPrefix      string
	DefaultUserLimit  int
	SyncInterval      time.Duration
	AdminIDs          map[int64]bool
}

type app struct {
	cfg       config
	voip      *pgxpool.Pool
	gitea     *pgxpool.Pool
	templates *template.Template
}

type session struct {
	UserID   int64
	Username string
	IsAdmin  bool
}

type numberRow struct {
	ID           int64
	Number       string
	Slot         int
	Enabled      bool
	Registered   bool
	UserAgent    string
	Contact      string
	LastModified string
}

type homeData struct {
	Session session
	Numbers []numberRow
	Limit   int
	Message string
}

type adminUser struct {
	UserID      int64
	Username    string
	Active      bool
	Prohibited  bool
	Limit       int
	NumberCount int
	Registered  int
}

type adminData struct {
	Session session
	Users   []adminUser
}

type secretData struct {
	Session session
	Number  string
	Secret  string
	SIPURI  string
	Domain  string
}

type oauthTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
}

type giteaAPIUser struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	UserName string `json:"username"`
	Active   bool   `json:"active"`
	IsAdmin  bool   `json:"is_admin"`
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func loadConfig() (config, error) {
	defLimit, err := strconv.Atoi(getenv("VOIP_DEFAULT_USER_LIMIT", "5"))
	if err != nil || defLimit < 0 || defLimit > 100 {
		return config{}, fmt.Errorf("invalid VOIP_DEFAULT_USER_LIMIT")
	}
	syncInterval, err := time.ParseDuration(getenv("VOIP_SYNC_INTERVAL", "30s"))
	if err != nil || syncInterval < 5*time.Second {
		return config{}, fmt.Errorf("invalid VOIP_SYNC_INTERVAL")
	}
	admins := map[int64]bool{}
	for _, raw := range strings.Split(getenv("VOIP_ADMIN_GITEA_IDS", ""), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return config{}, fmt.Errorf("invalid VOIP_ADMIN_GITEA_IDS entry %q", raw)
		}
		admins[id] = true
	}
	c := config{
		Listen:            getenv("VOIP_LISTEN", ":8080"),
		WebBaseURL:        strings.TrimRight(getenv("VOIP_WEB_BASE_URL", ""), "/"),
		GiteaPublicURL:    strings.TrimRight(getenv("GITEA_PUBLIC_BASE_URL", ""), "/"),
		GiteaInternalURL:  strings.TrimRight(getenv("GITEA_INTERNAL_BASE_URL", ""), "/"),
		OAuthClientID:     getenv("VOIP_GITEA_OAUTH_CLIENT_ID", ""),
		OAuthClientSecret: getenv("VOIP_GITEA_OAUTH_CLIENT_SECRET", ""),
		VoIPDatabaseURL:   getenv("VOIP_DATABASE_URL", ""),
		GiteaDatabaseURL:  getenv("GITEA_DATABASE_URL", ""),
		SIPDomain:         getenv("VOIP_SIP_DOMAIN", ""),
		NumberPrefix:      getenv("VOIP_NUMBER_PREFIX", "11"),
		DefaultUserLimit:  defLimit,
		SyncInterval:      syncInterval,
		AdminIDs:          admins,
	}
	for name, value := range map[string]string{
		"VOIP_WEB_BASE_URL":              c.WebBaseURL,
		"GITEA_PUBLIC_BASE_URL":          c.GiteaPublicURL,
		"GITEA_INTERNAL_BASE_URL":        c.GiteaInternalURL,
		"VOIP_GITEA_OAUTH_CLIENT_ID":     c.OAuthClientID,
		"VOIP_GITEA_OAUTH_CLIENT_SECRET": c.OAuthClientSecret,
		"VOIP_DATABASE_URL":              c.VoIPDatabaseURL,
		"GITEA_DATABASE_URL":             c.GiteaDatabaseURL,
		"VOIP_SIP_DOMAIN":                c.SIPDomain,
	} {
		if value == "" || strings.Contains(value, "CHANGE_ME") {
			return config{}, fmt.Errorf("%s is not configured", name)
		}
	}
	return c, nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

func digestHashes(username, realm, password string) (string, string, string) {
	input := []byte(username + ":" + realm + ":" + password)
	m := md5.Sum(input) // SIP Digest MD5 interoperability, not password storage.
	s256 := sha256.Sum256(input)
	s512 := sha512.Sum512_256(input)
	return hex.EncodeToString(m[:]), hex.EncodeToString(s256[:]), hex.EncodeToString(s512[:])
}

func remoteIP(r *http.Request) net.IP {
	if xff := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); xff != "" {
		return net.ParseIP(xff)
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return net.ParseIP(host)
}

func (a *app) audit(ctx context.Context, actor int64, action, number string, target int64, r *http.Request, details any) {
	var raw []byte
	if details != nil {
		raw, _ = json.Marshal(details)
	}
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var ip any
	if r != nil {
		if parsed := remoteIP(r); parsed != nil {
			ip = parsed.String()
		}
	}
	_, err := a.voip.Exec(ctx, `
		INSERT INTO audit_log(actor_gitea_user_id, action, target_number, target_gitea_user_id, remote_ip, details)
		VALUES(NULLIF($1,0), $2, NULLIF($3,''), NULLIF($4,0), $5, $6::jsonb)`, actor, action, number, target, ip, string(raw))
	if err != nil {
		log.Printf("audit: %v", err)
	}
}

func (a *app) currentSession(r *http.Request) (session, error) {
	cookie, err := r.Cookie("voip_session")
	if err != nil || cookie.Value == "" {
		return session{}, errors.New("not authenticated")
	}
	var s session
	err = a.voip.QueryRow(r.Context(), `
		SELECT gitea_user_id, username, is_admin
		FROM web_sessions
		WHERE token_hash=$1 AND expires_at > now()`, tokenHash(cookie.Value)).Scan(&s.UserID, &s.Username, &s.IsAdmin)
	return s, err
}

func (a *app) withSession(next func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := a.currentSession(r)
		if err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, s)
	}
}

func (a *app) postOnly(next func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return a.withSession(func(w http.ResponseWriter, r *http.Request, s session) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !sameOrigin(origin, a.cfg.WebBaseURL) {
				http.Error(w, "invalid origin", http.StatusForbidden)
				return
			}
		} else {
			referer := r.Header.Get("Referer")
			if referer == "" || !sameOrigin(referer, a.cfg.WebBaseURL) {
				http.Error(w, "missing same-origin proof", http.StatusForbidden)
				return
			}
		}
		next(w, r, s)
	})
}

func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; form-action 'self' https://sirherobrine23.com.br; frame-ancestors 'none'; base-uri 'none'")
		next.ServeHTTP(w, r)
	})
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken(24)
	if err != nil {
		http.Error(w, "random source failed", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "voip_oauth_state", Value: state, Path: "/oauth/callback", MaxAge: 600, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	q := url.Values{}
	q.Set("client_id", a.cfg.OAuthClientID)
	q.Set("redirect_uri", a.cfg.WebBaseURL+"/oauth/callback")
	q.Set("response_type", "code")
	q.Set("state", state)
	http.Redirect(w, r, a.cfg.GiteaPublicURL+"/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

func (a *app) oauthCallback(w http.ResponseWriter, r *http.Request) {
	stateCookie, err := r.Cookie("voip_oauth_state")
	if err != nil || stateCookie.Value == "" || subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(r.URL.Query().Get("state"))) != 1 {
		http.Error(w, "invalid OAuth state", http.StatusForbidden)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "missing OAuth code", http.StatusBadRequest)
		return
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", a.cfg.OAuthClientID)
	form.Set("client_secret", a.cfg.OAuthClientSecret)
	form.Set("redirect_uri", a.cfg.WebBaseURL+"/oauth/callback")
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, a.cfg.GiteaInternalURL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "OAuth token exchange failed", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		log.Printf("oauth token: status=%s body=%q", resp.Status, string(b))
		http.Error(w, "OAuth token exchange rejected", 502)
		return
	}
	var tok oauthTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		http.Error(w, "invalid OAuth token response", 502)
		return
	}

	req, _ = http.NewRequestWithContext(r.Context(), http.MethodGet, a.cfg.GiteaInternalURL+"/api/v1/user", nil)
	req.Header.Set("Authorization", "token "+tok.AccessToken)
	req.Header.Set("Accept", "application/json")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "Gitea user request failed", 502)
		return
	}
	defer resp2.Body.Close()
	if resp2.StatusCode/100 != 2 {
		http.Error(w, "Gitea user request rejected", 502)
		return
	}
	var gu giteaAPIUser
	if err := json.NewDecoder(resp2.Body).Decode(&gu); err != nil || gu.ID <= 0 {
		http.Error(w, "invalid Gitea user", 502)
		return
	}
	username := gu.Login
	if username == "" {
		username = gu.UserName
	}

	var active, prohibited bool
	err = a.voip.QueryRow(r.Context(), `SELECT active, prohibit_login FROM gitea_users WHERE gitea_user_id=$1`, gu.ID).Scan(&active, &prohibited)
	if err != nil || !active || prohibited {
		http.Error(w, "Gitea account is not eligible for VoIP", http.StatusForbidden)
		return
	}

	token, err := randomToken(32)
	if err != nil {
		http.Error(w, "random source failed", 500)
		return
	}
	isAdmin := a.cfg.AdminIDs[gu.ID]
	_, err = a.voip.Exec(r.Context(), `
		INSERT INTO web_sessions(token_hash,gitea_user_id,username,is_admin,expires_at)
		VALUES($1,$2,$3,$4,now()+interval '7 days')`, tokenHash(token), gu.ID, username, isAdmin)
	if err != nil {
		http.Error(w, "session creation failed", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "voip_session", Value: token, Path: "/", MaxAge: 7 * 86400, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: "voip_oauth_state", Value: "", Path: "/oauth/callback", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	a.audit(r.Context(), gu.ID, "login", "", gu.ID, r, nil)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) logout(w http.ResponseWriter, r *http.Request, s session) {
	if c, err := r.Cookie("voip_session"); err == nil {
		_, _ = a.voip.Exec(r.Context(), `DELETE FROM web_sessions WHERE token_hash=$1`, tokenHash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: "voip_session", Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	a.audit(r.Context(), s.UserID, "logout", "", s.UserID, r, nil)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) userLimit(ctx context.Context, uid int64) int {
	var limit int
	err := a.voip.QueryRow(ctx, `SELECT max_numbers FROM user_limits WHERE gitea_user_id=$1`, uid).Scan(&limit)
	if err != nil {
		return a.cfg.DefaultUserLimit
	}
	return limit
}

func (a *app) listNumbers(ctx context.Context, uid int64) ([]numberRow, error) {
	rows, err := a.voip.Query(ctx, `
		SELECT n.id,n.number,n.slot,n.enabled,
		       EXISTS(SELECT 1 FROM location l WHERE l.username=n.number AND l.domain=$2 AND l.expires > extract(epoch from now())::int),
		       COALESCE((SELECT l.user_agent FROM location l WHERE l.username=n.number AND l.domain=$2 AND l.expires > extract(epoch from now())::int ORDER BY l.last_modified DESC LIMIT 1),''),
		       COALESCE((SELECT l.contact FROM location l WHERE l.username=n.number AND l.domain=$2 AND l.expires > extract(epoch from now())::int ORDER BY l.last_modified DESC LIMIT 1),''),
		       COALESCE((SELECT to_char(l.last_modified,'YYYY-MM-DD HH24:MI:SS') FROM location l WHERE l.username=n.number AND l.domain=$2 ORDER BY l.last_modified DESC LIMIT 1),'')
		FROM voip_numbers n WHERE n.gitea_user_id=$1 ORDER BY n.slot`, uid, a.cfg.SIPDomain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []numberRow
	for rows.Next() {
		var n numberRow
		if err := rows.Scan(&n.ID, &n.Number, &n.Slot, &n.Enabled, &n.Registered, &n.UserAgent, &n.Contact, &n.LastModified); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (a *app) home(w http.ResponseWriter, r *http.Request, s session) {
	numbers, err := a.listNumbers(r.Context(), s.UserID)
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	_ = a.templates.ExecuteTemplate(w, "home.html", homeData{Session: s, Numbers: numbers, Limit: a.userLimit(r.Context(), s.UserID), Message: r.URL.Query().Get("message")})
}

func firstFreeSlot(ctx context.Context, db *pgxpool.Pool, uid int64) (int, error) {
	rows, err := db.Query(ctx, `SELECT slot FROM voip_numbers WHERE gitea_user_id=$1 ORDER BY slot`, uid)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	used := [100]bool{}
	for rows.Next() {
		var s int
		if err := rows.Scan(&s); err != nil {
			return 0, err
		}
		if s >= 0 && s < 100 {
			used[s] = true
		}
	}
	for i := 0; i < 100; i++ {
		if !used[i] {
			return i, nil
		}
	}
	return 0, errors.New("no free slots")
}

func (a *app) createNumberFor(ctx context.Context, actor session, targetUID int64, r *http.Request) (string, string, error) {
	if targetUID <= 0 || targetUID > 999999999 {
		return "", "", errors.New("Gitea UID is outside the 9-digit number namespace")
	}
	var active, prohibited bool
	if err := a.voip.QueryRow(ctx, `SELECT active,prohibit_login FROM gitea_users WHERE gitea_user_id=$1`, targetUID).Scan(&active, &prohibited); err != nil {
		return "", "", errors.New("unknown user")
	}
	if !active || prohibited {
		return "", "", errors.New("user is inactive")
	}
	limit := a.userLimit(ctx, targetUID)
	var count int
	if err := a.voip.QueryRow(ctx, `SELECT count(*) FROM voip_numbers WHERE gitea_user_id=$1`, targetUID).Scan(&count); err != nil {
		return "", "", err
	}
	if count >= limit {
		return "", "", fmt.Errorf("number limit reached (%d)", limit)
	}
	slot, err := firstFreeSlot(ctx, a.voip, targetUID)
	if err != nil {
		return "", "", err
	}
	number := fmt.Sprintf("%s%09d%02d", a.cfg.NumberPrefix, targetUID, slot)
	secret, err := randomToken(24)
	if err != nil {
		return "", "", err
	}
	ha1, h256, h512 := digestHashes(number, a.cfg.SIPDomain, secret)
	tx, err := a.voip.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `INSERT INTO voip_numbers(gitea_user_id,slot,number,ha1,ha1_sha256,ha1_sha512t256) VALUES($1,$2,$3,$4,$5,$6)`, targetUID, slot, number, ha1, h256, h512)
	if err != nil {
		return "", "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO subscriber(username,domain,password,ha1,ha1_sha256,ha1_sha512t256) VALUES($1,$2,'',$3,$4,$5) ON CONFLICT(username,domain) DO UPDATE SET ha1=excluded.ha1,ha1_sha256=excluded.ha1_sha256,ha1_sha512t256=excluded.ha1_sha512t256`, number, a.cfg.SIPDomain, ha1, h256, h512)
	if err != nil {
		return "", "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", err
	}
	a.audit(ctx, actor.UserID, "number.create", number, targetUID, r, map[string]any{"slot": slot})
	return number, secret, nil
}

func (a *app) createNumber(w http.ResponseWriter, r *http.Request, s session) {
	number, secret, err := a.createNumberFor(r.Context(), s, s.UserID, r)
	if err != nil {
		http.Redirect(w, r, "/?message="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	_ = a.templates.ExecuteTemplate(w, "secret.html", secretData{Session: s, Number: number, Secret: secret, SIPURI: "sip:" + number + "@" + a.cfg.SIPDomain, Domain: a.cfg.SIPDomain})
}

func (a *app) ownedNumber(ctx context.Context, s session, id int64) (string, int64, error) {
	var number string
	var uid int64
	err := a.voip.QueryRow(ctx, `SELECT number,gitea_user_id FROM voip_numbers WHERE id=$1`, id).Scan(&number, &uid)
	if err != nil {
		return "", 0, err
	}
	if uid != s.UserID && !s.IsAdmin {
		return "", 0, errors.New("forbidden")
	}
	return number, uid, nil
}

func parseID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (a *app) resetNumber(w http.ResponseWriter, r *http.Request, s session) {
	id, err := parseID(r)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	number, uid, err := a.ownedNumber(r.Context(), s, id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	secret, _ := randomToken(24)
	ha1, h256, h512 := digestHashes(number, a.cfg.SIPDomain, secret)
	tx, err := a.voip.Begin(r.Context())
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `UPDATE voip_numbers SET ha1=$2,ha1_sha256=$3,ha1_sha512t256=$4,updated_at=now() WHERE id=$1`, id, ha1, h256, h512); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if _, err = tx.Exec(r.Context(), `UPDATE subscriber SET ha1=$2,ha1_sha256=$3,ha1_sha512t256=$4 WHERE username=$1 AND domain=$5`, number, ha1, h256, h512, a.cfg.SIPDomain); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if _, err = tx.Exec(r.Context(), `DELETE FROM location WHERE username=$1 AND domain=$2`, number, a.cfg.SIPDomain); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	a.audit(r.Context(), s.UserID, "number.reset_secret", number, uid, r, nil)
	_ = a.templates.ExecuteTemplate(w, "secret.html", secretData{Session: s, Number: number, Secret: secret, SIPURI: "sip:" + number + "@" + a.cfg.SIPDomain, Domain: a.cfg.SIPDomain})
}

func (a *app) toggleNumber(w http.ResponseWriter, r *http.Request, s session) {
	id, err := parseID(r)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	number, uid, err := a.ownedNumber(r.Context(), s, id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	var enabled bool
	if err := a.voip.QueryRow(r.Context(), `UPDATE voip_numbers SET enabled=NOT enabled,updated_at=now() WHERE id=$1 RETURNING enabled`, id).Scan(&enabled); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if enabled {
		_, err = a.voip.Exec(r.Context(), `INSERT INTO subscriber(username,domain,password,ha1,ha1_sha256,ha1_sha512t256) SELECT number,$2,'',ha1,ha1_sha256,ha1_sha512t256 FROM voip_numbers WHERE id=$1 ON CONFLICT(username,domain) DO UPDATE SET ha1=excluded.ha1,ha1_sha256=excluded.ha1_sha256,ha1_sha512t256=excluded.ha1_sha512t256`, id, a.cfg.SIPDomain)
	} else {
		_, err = a.voip.Exec(r.Context(), `DELETE FROM subscriber WHERE username=$1 AND domain=$2; DELETE FROM location WHERE username=$1 AND domain=$2`, number, a.cfg.SIPDomain)
	}
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	a.audit(r.Context(), s.UserID, "number.toggle", number, uid, r, map[string]any{"enabled": enabled})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) deleteNumber(w http.ResponseWriter, r *http.Request, s session) {
	id, err := parseID(r)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	number, uid, err := a.ownedNumber(r.Context(), s, id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	tx, err := a.voip.Begin(r.Context())
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	defer tx.Rollback(r.Context())
	_, _ = tx.Exec(r.Context(), `DELETE FROM location WHERE username=$1 AND domain=$2`, number, a.cfg.SIPDomain)
	_, _ = tx.Exec(r.Context(), `DELETE FROM subscriber WHERE username=$1 AND domain=$2`, number, a.cfg.SIPDomain)
	if _, err = tx.Exec(r.Context(), `DELETE FROM voip_numbers WHERE id=$1`, id); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		http.Error(w, "database error", 500)
		return
	}
	a.audit(r.Context(), s.UserID, "number.delete", number, uid, r, nil)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) admin(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", 403)
		return
	}
	rows, err := a.voip.Query(r.Context(), `
		SELECT u.gitea_user_id,u.username,u.active,u.prohibit_login,
		       COALESCE(l.max_numbers,$1), count(n.id),
		       count(n.id) FILTER (WHERE EXISTS(SELECT 1 FROM location loc WHERE loc.username=n.number AND loc.domain=$2 AND loc.expires > extract(epoch from now())::int))
		FROM gitea_users u LEFT JOIN user_limits l USING(gitea_user_id)
		LEFT JOIN voip_numbers n USING(gitea_user_id)
		GROUP BY u.gitea_user_id,u.username,u.active,u.prohibit_login,l.max_numbers
		ORDER BY lower(u.username)`, a.cfg.DefaultUserLimit, a.cfg.SIPDomain)
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	defer rows.Close()
	var users []adminUser
	for rows.Next() {
		var u adminUser
		if err := rows.Scan(&u.UserID, &u.Username, &u.Active, &u.Prohibited, &u.Limit, &u.NumberCount, &u.Registered); err != nil {
			http.Error(w, "database error", 500)
			return
		}
		users = append(users, u)
	}
	_ = a.templates.ExecuteTemplate(w, "admin.html", adminData{Session: s, Users: users})
}

func (a *app) adminLimit(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", 403)
		return
	}
	uid, err := strconv.ParseInt(r.FormValue("uid"), 10, 64)
	limit, err2 := strconv.Atoi(r.FormValue("limit"))
	if err != nil || err2 != nil || limit < 0 || limit > 100 {
		http.Error(w, "bad value", 400)
		return
	}
	_, err = a.voip.Exec(r.Context(), `INSERT INTO user_limits(gitea_user_id,max_numbers,updated_at) VALUES($1,$2,now()) ON CONFLICT(gitea_user_id) DO UPDATE SET max_numbers=excluded.max_numbers,updated_at=now()`, uid, limit)
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	a.audit(r.Context(), s.UserID, "user.limit", "", uid, r, map[string]any{"limit": limit})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *app) adminCreate(w http.ResponseWriter, r *http.Request, s session) {
	if !s.IsAdmin {
		http.Error(w, "forbidden", 403)
		return
	}
	uid, err := strconv.ParseInt(r.FormValue("uid"), 10, 64)
	if err != nil {
		http.Error(w, "bad uid", 400)
		return
	}
	number, secret, err := a.createNumberFor(r.Context(), s, uid, r)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	_ = a.templates.ExecuteTemplate(w, "secret.html", secretData{Session: s, Number: number, Secret: secret, SIPURI: "sip:" + number + "@" + a.cfg.SIPDomain, Domain: a.cfg.SIPDomain})
}

func (a *app) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.voip.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"ok":true}`)
}

func (a *app) syncUsers(ctx context.Context) error {
	rows, err := a.gitea.Query(ctx, `SELECT id,name,is_active,prohibit_login FROM public."user" WHERE type=0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	tx, err := a.voip.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	seen := map[int64]bool{}
	for rows.Next() {
		var id int64
		var name string
		var active, prohibited bool
		if err := rows.Scan(&id, &name, &active, &prohibited); err != nil {
			return err
		}
		seen[id] = true
		_, err = tx.Exec(ctx, `INSERT INTO gitea_users(gitea_user_id,username,active,prohibit_login,synced_at) VALUES($1,$2,$3,$4,now()) ON CONFLICT(gitea_user_id) DO UPDATE SET username=excluded.username,active=excluded.active,prohibit_login=excluded.prohibit_login,synced_at=now()`, id, name, active, prohibited)
		if err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Gitea users removed since the previous pass are made ineligible.
	var ids []int64
	for id := range seen {
		ids = append(ids, id)
	}
	_, _ = tx.Exec(ctx, `UPDATE gitea_users SET active=false,synced_at=now() WHERE NOT (gitea_user_id = ANY($1::bigint[]))`, ids)
	// Reconcile OpenSIPS auth material from enabled numbers of eligible users.
	_, err = tx.Exec(ctx, `DELETE FROM subscriber s WHERE NOT EXISTS (
		SELECT 1 FROM voip_numbers n JOIN gitea_users u USING(gitea_user_id)
		WHERE n.number=s.username AND s.domain=$1 AND n.enabled AND u.active AND NOT u.prohibit_login
	)`, a.cfg.SIPDomain)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO subscriber(username,domain,password,ha1,ha1_sha256,ha1_sha512t256)
		SELECT n.number,$1,'',n.ha1,n.ha1_sha256,n.ha1_sha512t256 FROM voip_numbers n JOIN gitea_users u USING(gitea_user_id)
		WHERE n.enabled AND u.active AND NOT u.prohibit_login
		ON CONFLICT(username,domain) DO UPDATE SET ha1=excluded.ha1,ha1_sha256=excluded.ha1_sha256,ha1_sha512t256=excluded.ha1_sha512t256`, a.cfg.SIPDomain)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM location l WHERE l.domain=$1 AND NOT EXISTS (SELECT 1 FROM subscriber s WHERE s.username=l.username AND s.domain=l.domain)`, a.cfg.SIPDomain)
	if err != nil {
		return err
	}
	_, _ = tx.Exec(ctx, `DELETE FROM web_sessions WHERE expires_at <= now()`)
	return tx.Commit(ctx)
}

func (a *app) syncLoop(ctx context.Context) {
	for {
		if err := a.syncUsers(ctx); err != nil {
			log.Printf("Gitea sync: %v", err)
		}
		t := time.NewTimer(a.cfg.SyncInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	voip, err := pgxpool.New(ctx, cfg.VoIPDatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer voip.Close()
	gitea, err := pgxpool.New(ctx, cfg.GiteaDatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer gitea.Close()
	tpls, err := template.ParseGlob("/app/templates/*.html")
	if err != nil {
		log.Fatal(err)
	}
	a := &app{cfg: cfg, voip: voip, gitea: gitea, templates: tpls}
	if err := a.syncUsers(ctx); err != nil {
		log.Fatalf("initial Gitea sync: %v", err)
	}
	go a.syncLoop(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /oauth/callback", a.oauthCallback)
	mux.HandleFunc("GET /", a.withSession(a.home))
	mux.HandleFunc("POST /logout", a.postOnly(a.logout))
	mux.HandleFunc("POST /numbers", a.postOnly(a.createNumber))
	mux.HandleFunc("POST /numbers/{id}/reset", a.postOnly(a.resetNumber))
	mux.HandleFunc("POST /numbers/{id}/toggle", a.postOnly(a.toggleNumber))
	mux.HandleFunc("POST /numbers/{id}/delete", a.postOnly(a.deleteNumber))
	mux.HandleFunc("GET /admin", a.withSession(a.admin))
	mux.HandleFunc("POST /admin/limit", a.postOnly(a.adminLimit))
	mux.HandleFunc("POST /admin/numbers", a.postOnly(a.adminCreate))

	srv := &http.Server{Addr: cfg.Listen, Handler: securityHeaders(mux), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("voip-api listening on %s", cfg.Listen)
	log.Fatal(srv.ListenAndServe())
}
