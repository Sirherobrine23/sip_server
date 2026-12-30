package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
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
	Listen                string
	WebBaseURL            string
	GiteaPublicURL        string
	GiteaInternalURL      string
	OAuthClientID         string
	OAuthClientSecret     string
	VoIPDatabaseURL       string
	GiteaDatabaseURL      string
	SIPDomain             string
	NumberPrefix          string
	DefaultUserLimit      int
	SyncInterval          time.Duration
	AdminIDs              map[int64]bool
	AsteriskAMIAddr       string
	AsteriskAMIUser       string
	AsteriskAMIPass       string
	OpenSIPSInternal      string
	RadioAudioListen      string
	RadioAudioAllowedCIDR string
	RadioGardenAPIBase    string
	RadioGardenUserAgent  string
	RadioGardenSeedQuery  string
	SIPListen             string
	SIPAdvertiseIP        string
	RecordingsDir         string
}

type app struct {
	cfg       config
	voip      *pgxpool.Pool
	gitea     *pgxpool.Pool
	templates *template.Template
	sipSrv    *sipAppServer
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

type directoryPhone struct {
	Number     string
	Registered bool
}

type directoryUser struct {
	UserID   int64
	Username string
	Phones   []directoryPhone
}

type homeData struct {
	Session         session
	Lang            string
	T               map[string]string
	Numbers         []numberRow
	Recordings      []recordingEntry
	Directory       []directoryUser
	Limit           int
	HasOnlineSource bool
	Message         string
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
	Lang    string
	T       map[string]string
	Users   []adminUser
}

type secretData struct {
	Session  session
	Lang     string
	T        map[string]string
	NumberID int64
	Number   string
	Secret   string
	SIPURI   string
	Domain   string
}

type openWrtData struct {
	Session  session
	Lang     string
	T        map[string]string
	NumberID int64
	Number   string
	Domain   string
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

var translations = map[string]map[string]string{
	"pt-BR": {
		"admin":                   "Admin",
		"logout":                  "Sair",
		"language":                "Idioma",
		"my_numbers":              "Meus números",
		"create_number":           "+ Criar número",
		"my_phones":               "Meus telefones",
		"slot":                    "Slot",
		"number":                  "Número",
		"status":                  "Estado",
		"registration":            "Registro",
		"user_agent_contact":      "User-Agent / contato",
		"actions":                 "Ações",
		"active":                  "ativo",
		"disabled":                "desativado",
		"online":                  "online",
		"offline":                 "offline",
		"test_phone":              "☎ Testar telefone",
		"reset_secret":            "Reset segredo",
		"deactivate":              "Desativar",
		"activate":                "Ativar",
		"delete":                  "Excluir",
		"no_numbers":              "Nenhum número provisionado.",
		"directory_title":         "Lista de telefones dos usuários",
		"directory_help":          "Clique em Ligar: primeiro o servidor chama um dos seus telefones online; quando você atender, ele chama o número de destino.",
		"need_online_source":      "Você precisa ter pelo menos um telefone online para usar click-to-call.",
		"source":                  "Origem",
		"source_phone":            "Telefone de origem",
		"call":                    "☎ Ligar",
		"no_directory":            "Nenhum telefone disponível no diretório.",
		"back_my_voip":            "← Meu VoIP",
		"admin_title":             "Administração VoIP",
		"gitea":                   "Gitea",
		"numbers":                 "Números",
		"limit":                   "Limite",
		"blocked":                 "bloqueado",
		"save":                    "Salvar",
		"add_number":              "+ número",
		"sip_credential_created":  "Credencial SIP criada",
		"save_secret_now":         "Guarde o segredo agora.",
		"secret_notice":           "Ele não é armazenado em texto puro e não poderá ser exibido novamente; somente resetado.",
		"number_user":             "Número / usuário",
		"uri":                     "URI",
		"server":                  "Servidor",
		"secret":                  "Segredo",
		"back_numbers":            "Voltar aos números",
		"call_limit":              "limite de 5 chamadas por minuto atingido",
		"source_not_found":        "número de origem não encontrado",
		"source_disabled":         "número de origem está desativado",
		"source_offline":          "número de origem está offline",
		"target_not_found":        "telefone de destino não encontrado",
		"target_offline":          "telefone de destino está offline",
		"same_number":             "origem e destino são o mesmo número",
		"calling_test_prefix":     "Chamando ",
		"calling_test_suffix":     "; atenda para iniciar o teste de eco.",
		"calling_prefix":          "Chamando seu telefone ",
		"calling_middle":          "; ao atender, o servidor ligará para ",
		"calling_suffix":          ".",
		"openwrt":                 "OpenWrt",
		"openwrt_title":           "Configuração OpenWrt",
		"openwrt_help":            "Gere os arquivos do Asterisk para registrar este número no serviço e ligar uma porta FXS EN75xx.",
		"fxs_line":                "Linha FXS",
		"transport":               "Transporte SIP",
		"country":                 "País / tons",
		"sip_secret":              "Segredo SIP",
		"sip_secret_optional":     "Opcional. Se ficar vazio, o arquivo será gerado com CHANGE_ME. Se informado, o segredo é validado e incluído no pacote, sem ser armazenado em texto puro.",
		"download_bundle":         "Baixar pacote OpenWrt",
		"download_template":       "Baixar template sem segredo",
		"openwrt_ready":           "Pacote pronto para /etc/asterisk",
		"test_channels":           "Canais de teste",
		"test_channels_help":      "Disque estes ramais a partir de qualquer telefone registrado.",
		"test_echo":               "Echo de áudio",
		"test_tone":               "Tom de áudio",
		"test_dtmf":               "Leitura de DTMF",
		"test_radio":              "Radio Garden interativo",
		"test_radio_help":         "No 603 a rádio padrão começa automaticamente. Digite o ID de uma rádio e # (ou aguarde 1,5 s) para trocar; * volta para a rádio padrão.",
		"test_milliwatt":          "Tom de referência 1004 Hz (0 dBm0, 10 s)",
		"test_record":             "Grava 5 segundos após o bip, reproduz e salva os últimos 5 áudios abaixo",
		"recordings_title":        "Gravações do 605",
		"recordings_help":         "As últimas 5 gravações por ramal ficam salvas em WAV para ouvir ou baixar.",
		"no_recordings":           "Nenhuma gravação do 605 ainda.",
		"download":                "Baixar WAV",
		"codec":                   "Codec",
		"date":                    "Data",
		"size":                    "Tamanho",
		"audio":                   "Áudio",
		"recording_deleted":       "Gravação removida.",
		"radio_list":              "Rádios / IDs",
		"radio_list_title":        "Rádios disponíveis",
		"radio_list_help":         "Durante a chamada para 603, digite o ID da rádio e #. Também é possível aguardar 1,5 segundo após o último dígito. Pressione * para voltar à rádio padrão.",
		"radio_id":                "ID",
		"radio_station":           "Estação",
		"radio_place":             "Local",
		"radio_default":           "padrão",
		"radio_admin":             "Rádios",
		"radio_admin_title":       "Administração de rádios",
		"radio_search":            "Buscar no Radio Garden",
		"radio_search_query":      "Buscar por rádio, cidade ou país",
		"radio_search_button":     "Buscar",
		"radio_search_help":       "A busca consulta o catálogo do Radio Garden e mostra o ID original da estação. Nada é adicionado até você escolher Adicionar.",
		"radio_search_results":    "Resultados do Radio Garden",
		"radio_garden_id":         "ID Radio Garden",
		"radio_add":               "Adicionar",
		"radio_added":             "já adicionada",
		"radio_no_results":        "Nenhuma estação encontrada para esta busca.",
		"radio_local_search":      "Buscar nas rádios disponíveis",
		"radio_local_search_help": "Digite o nome, local ou ID para encontrar rapidamente o número que deve ser discado no 603.",
		"radio_set_default":       "Definir padrão",
		"radio_enable":            "Ativar",
		"radio_disable":           "Desativar",
		"radio_delete":            "Excluir",
		"radio_none":              "Nenhuma rádio cadastrada. Um administrador pode importar estações do Radio Garden.",
	},
	"en-US": {
		"admin":                   "Admin",
		"logout":                  "Sign out",
		"language":                "Language",
		"my_numbers":              "My numbers",
		"create_number":           "+ Create number",
		"my_phones":               "My phones",
		"slot":                    "Slot",
		"number":                  "Number",
		"status":                  "Status",
		"registration":            "Registration",
		"user_agent_contact":      "User-Agent / contact",
		"actions":                 "Actions",
		"active":                  "active",
		"disabled":                "disabled",
		"online":                  "online",
		"offline":                 "offline",
		"test_phone":              "☎ Test phone",
		"reset_secret":            "Reset secret",
		"deactivate":              "Disable",
		"activate":                "Enable",
		"delete":                  "Delete",
		"no_numbers":              "No numbers provisioned.",
		"directory_title":         "User phone directory",
		"directory_help":          "Click Call: the server first calls one of your online phones; after you answer, it calls the destination number.",
		"need_online_source":      "You need at least one online phone to use click-to-call.",
		"source":                  "Source",
		"source_phone":            "Source phone",
		"call":                    "☎ Call",
		"no_directory":            "No phones available in the directory.",
		"back_my_voip":            "← My VoIP",
		"admin_title":             "VoIP Administration",
		"gitea":                   "Gitea",
		"numbers":                 "Numbers",
		"limit":                   "Limit",
		"blocked":                 "blocked",
		"save":                    "Save",
		"add_number":              "+ number",
		"sip_credential_created":  "SIP credential created",
		"save_secret_now":         "Save the secret now.",
		"secret_notice":           "It is not stored in plaintext and cannot be displayed again; it can only be reset.",
		"number_user":             "Number / username",
		"uri":                     "URI",
		"server":                  "Server",
		"secret":                  "Secret",
		"back_numbers":            "Back to numbers",
		"call_limit":              "limit of 5 calls per minute reached",
		"source_not_found":        "source number not found",
		"source_disabled":         "source number is disabled",
		"source_offline":          "source number is offline",
		"target_not_found":        "destination phone not found",
		"target_offline":          "destination phone is offline",
		"same_number":             "source and destination are the same number",
		"calling_test_prefix":     "Calling ",
		"calling_test_suffix":     "; answer to start the echo test.",
		"calling_prefix":          "Calling your phone ",
		"calling_middle":          "; after you answer, the server will call ",
		"calling_suffix":          ".",
		"openwrt":                 "OpenWrt",
		"openwrt_title":           "OpenWrt configuration",
		"openwrt_help":            "Generate Asterisk files to register this number with the service and drive an EN75xx FXS line.",
		"fxs_line":                "FXS line",
		"transport":               "SIP transport",
		"country":                 "Country / tones",
		"sip_secret":              "SIP secret",
		"sip_secret_optional":     "Optional. If left blank, the files use CHANGE_ME. If provided, the secret is validated and included in the bundle without being stored as plaintext.",
		"download_bundle":         "Download OpenWrt bundle",
		"download_template":       "Download template without secret",
		"openwrt_ready":           "Bundle ready for /etc/asterisk",
		"test_channels":           "Test channels",
		"test_channels_help":      "Dial these extensions from any registered phone.",
		"test_echo":               "Audio echo",
		"test_tone":               "Audio tone",
		"test_dtmf":               "DTMF readback",
		"test_radio":              "Interactive Radio Garden",
		"test_radio_help":         "On 603 the default station starts automatically. Enter a radio ID and # (or wait 1.5 s) to switch; * returns to the default station.",
		"test_milliwatt":          "1004 Hz reference tone (0 dBm0, 10 s)",
		"test_record":             "Records 5 seconds after the beep, plays it back, and keeps the last 5 WAVs below",
		"recordings_title":        "605 Recordings",
		"recordings_help":         "The last 5 recordings per number are saved as WAV for playback or download.",
		"no_recordings":           "No 605 recordings yet.",
		"download":                "Download WAV",
		"codec":                   "Codec",
		"date":                    "Date",
		"size":                    "Size",
		"audio":                   "Audio",
		"recording_deleted":       "Recording deleted.",
		"radio_list":              "Radios / IDs",
		"radio_list_title":        "Available radios",
		"radio_list_help":         "While on extension 603, enter the radio ID followed by #. You may also wait 1.5 seconds after the last digit. Press * to return to the default radio.",
		"radio_id":                "ID",
		"radio_station":           "Station",
		"radio_place":             "Location",
		"radio_default":           "default",
		"radio_admin":             "Radios",
		"radio_admin_title":       "Radio administration",
		"radio_search":            "Search Radio Garden",
		"radio_search_query":      "Search by station, city, or country",
		"radio_search_button":     "Search",
		"radio_search_help":       "Search queries the Radio Garden catalog and shows the station's original ID. Nothing is added until you choose Add.",
		"radio_search_results":    "Radio Garden results",
		"radio_garden_id":         "Radio Garden ID",
		"radio_add":               "Add",
		"radio_added":             "already added",
		"radio_no_results":        "No stations were found for this search.",
		"radio_local_search":      "Search available radios",
		"radio_local_search_help": "Enter a name, location, or ID to quickly find the number to dial on 603.",
		"radio_set_default":       "Set default",
		"radio_enable":            "Enable",
		"radio_disable":           "Disable",
		"radio_delete":            "Delete",
		"radio_none":              "No radios are configured. An administrator can import stations from Radio Garden.",
	},
}

func normalizeLanguage(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch {
	case value == "en-us", value == "en", strings.HasPrefix(value, "en-"):
		return "en-US"
	case value == "pt-br", value == "pt", strings.HasPrefix(value, "pt-"):
		return "pt-BR"
	default:
		return ""
	}
}

func requestLanguage(r *http.Request) string {
	if c, err := r.Cookie("voip_lang"); err == nil {
		if lang := normalizeLanguage(c.Value); lang != "" {
			return lang
		}
	}
	for _, item := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		if lang := normalizeLanguage(strings.SplitN(item, ";", 2)[0]); lang != "" {
			return lang
		}
	}
	return "pt-BR"
}

func textFor(r *http.Request) (string, map[string]string) {
	lang := requestLanguage(r)
	return lang, translations[lang]
}

func localRedirectTarget(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" {
		return "/"
	}
	return raw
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
		Listen:                getenv("VOIP_LISTEN", ":8080"),
		WebBaseURL:            strings.TrimRight(getenv("VOIP_WEB_BASE_URL", ""), "/"),
		GiteaPublicURL:        strings.TrimRight(getenv("GITEA_PUBLIC_BASE_URL", ""), "/"),
		GiteaInternalURL:      strings.TrimRight(getenv("GITEA_INTERNAL_BASE_URL", ""), "/"),
		OAuthClientID:         getenv("VOIP_GITEA_OAUTH_CLIENT_ID", ""),
		OAuthClientSecret:     getenv("VOIP_GITEA_OAUTH_CLIENT_SECRET", ""),
		VoIPDatabaseURL:       getenv("VOIP_DATABASE_URL", ""),
		GiteaDatabaseURL:      getenv("GITEA_DATABASE_URL", ""),
		SIPDomain:             getenv("VOIP_SIP_DOMAIN", ""),
		NumberPrefix:          getenv("VOIP_NUMBER_PREFIX", "11"),
		DefaultUserLimit:      defLimit,
		SyncInterval:          syncInterval,
		AdminIDs:              admins,
		AsteriskAMIAddr:       getenv("VOIP_ASTERISK_AMI_ADDR", "asterisk:5038"),
		AsteriskAMIUser:       getenv("VOIP_ASTERISK_AMI_USER", ""),
		AsteriskAMIPass:       getenv("VOIP_ASTERISK_AMI_PASS", ""),
		OpenSIPSInternal:      getenv("VOIP_OPENSIPS_INTERNAL_ADDR", "10.4.0.21:5060"),
		RadioAudioListen:      getenv("VOIP_RADIO_AUDIO_LISTEN", ":9019"),
		RadioAudioAllowedCIDR: getenv("VOIP_RADIO_AUDIO_ALLOWED_CIDR", "10.4.0.25/32"),
		RadioGardenAPIBase:    strings.TrimRight(getenv("VOIP_RADIO_GARDEN_API_BASE", "https://radio.garden/api"), "/"),
		RadioGardenUserAgent:  getenv("VOIP_RADIO_GARDEN_USER_AGENT", "Mozilla/5.0 RadioGarden-VoIP-Lab/1.0"),
		RadioGardenSeedQuery:  getenv("VOIP_RADIO_SEED_QUERY", "São Paulo"),
		SIPListen:             getenv("VOIP_SIP_LISTEN", ":5060"),
		SIPAdvertiseIP:        getenv("VOIP_SIP_ADVERTISE_IP", ""),
		RecordingsDir:         getenv("VOIP_RECORDINGS_DIR", "/data/recordings"),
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
		"VOIP_ASTERISK_AMI_USER":         c.AsteriskAMIUser,
		"VOIP_ASTERISK_AMI_PASS":         c.AsteriskAMIPass,
	} {
		if value == "" || strings.Contains(value, "CHANGE_ME") {
			return config{}, fmt.Errorf("%s is not configured", name)
		}
	}
	if _, _, err := net.SplitHostPort(c.AsteriskAMIAddr); err != nil {
		return config{}, fmt.Errorf("invalid VOIP_ASTERISK_AMI_ADDR: %w", err)
	}
	if _, _, err := net.SplitHostPort(c.RadioAudioListen); err != nil {
		return config{}, fmt.Errorf("invalid VOIP_RADIO_AUDIO_LISTEN: %w", err)
	}
	if _, err := parseCIDRList(c.RadioAudioAllowedCIDR); err != nil {
		return config{}, fmt.Errorf("invalid VOIP_RADIO_AUDIO_ALLOWED_CIDR: %w", err)
	}
	for name, value := range map[string]string{
		"VOIP_ASTERISK_AMI_USER":      c.AsteriskAMIUser,
		"VOIP_ASTERISK_AMI_PASS":      c.AsteriskAMIPass,
		"VOIP_OPENSIPS_INTERNAL_ADDR": c.OpenSIPSInternal,
	} {
		if strings.ContainsAny(value, "\r\n\t ") {
			return config{}, fmt.Errorf("invalid whitespace in %s", name)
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

func (a *app) language(w http.ResponseWriter, r *http.Request) {
	lang := normalizeLanguage(r.URL.Query().Get("lang"))
	if lang == "" {
		http.Error(w, "unsupported language", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: "voip_lang", Value: lang, Path: "/", MaxAge: 365 * 86400,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, localRedirectTarget(r.URL.Query().Get("next")), http.StatusSeeOther)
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

func (a *app) listDirectory(ctx context.Context) ([]directoryUser, error) {
	rows, err := a.voip.Query(ctx, `
		SELECT u.gitea_user_id,u.username,n.number,
		       EXISTS(SELECT 1 FROM location l WHERE l.username=n.number AND l.domain=$1 AND l.expires > extract(epoch from now())::int)
		FROM gitea_users u
		JOIN voip_numbers n USING(gitea_user_id)
		WHERE u.active AND NOT u.prohibit_login AND n.enabled
		ORDER BY lower(u.username),u.gitea_user_id,n.slot`, a.cfg.SIPDomain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []directoryUser
	var current *directoryUser
	for rows.Next() {
		var uid int64
		var username, number string
		var registered bool
		if err := rows.Scan(&uid, &username, &number, &registered); err != nil {
			return nil, err
		}
		if current == nil || current.UserID != uid {
			out = append(out, directoryUser{UserID: uid, Username: username})
			current = &out[len(out)-1]
		}
		current.Phones = append(current.Phones, directoryPhone{Number: number, Registered: registered})
	}
	return out, rows.Err()
}

func readAMIMessage(br *bufio.Reader) (map[string]string, error) {
	msg := map[string]string{}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if len(msg) != 0 {
				return msg, nil
			}
			continue
		}
		if strings.HasPrefix(line, "Asterisk Call Manager/") {
			continue
		}
		if i := strings.IndexByte(line, ':'); i > 0 {
			msg[strings.ToLower(strings.TrimSpace(line[:i]))] = strings.TrimSpace(line[i+1:])
		}
	}
}

func writeAMIAction(w io.Writer, fields [][2]string) error {
	for _, field := range fields {
		if strings.ContainsAny(field[0], "\r\n") || strings.ContainsAny(field[1], "\r\n") {
			return errors.New("invalid AMI field")
		}
		if _, err := fmt.Fprintf(w, "%s: %s\r\n", field[0], field[1]); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\r\n")
	return err
}

func (a *app) amiAction(ctx context.Context, action [][2]string) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", a.cfg.AsteriskAMIAddr)
	if err != nil {
		return fmt.Errorf("Asterisk AMI unavailable: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(6 * time.Second))
	br := bufio.NewReader(conn)
	banner, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(banner, "Asterisk Call Manager/") {
		return errors.New("invalid Asterisk AMI banner")
	}
	if err := writeAMIAction(conn, [][2]string{
		{"Action", "Login"},
		{"Username", a.cfg.AsteriskAMIUser},
		{"Secret", a.cfg.AsteriskAMIPass},
		{"Events", "off"},
	}); err != nil {
		return err
	}
	resp, err := readAMIMessage(br)
	if err != nil {
		return err
	}
	if !strings.EqualFold(resp["response"], "Success") {
		return fmt.Errorf("Asterisk AMI login rejected: %s", resp["message"])
	}
	if err := writeAMIAction(conn, action); err != nil {
		return err
	}
	resp, err = readAMIMessage(br)
	if err != nil {
		return err
	}
	if !strings.EqualFold(resp["response"], "Success") {
		return fmt.Errorf("Asterisk originate rejected: %s", resp["message"])
	}
	return nil
}

func (a *app) originateTestCall(ctx context.Context, number string) error {
	if a.sipSrv == nil {
		return errors.New("SIP server not ready")
	}
	return a.sipSrv.originateTestCallViaSIP(number)
}

func (a *app) originateClickCall(ctx context.Context, source, target string) error {
	return a.amiAction(ctx, [][2]string{
		{"Action", "Originate"},
		{"ActionID", "web-call-" + strconv.FormatInt(time.Now().UnixNano(), 10)},
		{"Channel", fmt.Sprintf("PJSIP/opensips/sip:%s@%s", source, a.cfg.OpenSIPSInternal)},
		{"Context", "click-to-call"},
		{"Exten", target},
		{"Priority", "1"},
		{"CallerID", fmt.Sprintf(`"Chamar %s" <%s>`, target, target)},
		{"Variable", "CLICK_SOURCE=" + source},
		{"Variable", "CLICK_TARGET=" + target},
		{"Timeout", "30000"},
		{"Async", "true"},
		{"Codecs", "alaw,ulaw"},
	})
}

func (a *app) checkCallRate(ctx context.Context, uid int64) error {
	var recent int
	if err := a.voip.QueryRow(ctx, `
		SELECT count(*) FROM audit_log
		WHERE actor_gitea_user_id=$1 AND action IN ('call.test','call.originate')
		  AND created_at > now()-interval '1 minute'`, uid).Scan(&recent); err != nil {
		return err
	}
	if recent >= 5 {
		return errors.New("call rate limit")
	}
	return nil
}

func (a *app) ownedCallableNumber(ctx context.Context, s session, id int64) (string, error) {
	var number string
	var enabled, registered bool
	err := a.voip.QueryRow(ctx, `
		SELECT n.number,n.enabled,
		       EXISTS(SELECT 1 FROM location l WHERE l.username=n.number AND l.domain=$3 AND l.expires > extract(epoch from now())::int)
		FROM voip_numbers n WHERE n.id=$1 AND n.gitea_user_id=$2`, id, s.UserID, a.cfg.SIPDomain).Scan(&number, &enabled, &registered)
	if err != nil {
		return "", errors.New("source not found")
	}
	if !enabled {
		return "", errors.New("source disabled")
	}
	if !registered {
		return "", errors.New("source offline")
	}
	return number, nil
}

func (a *app) callableTarget(ctx context.Context, target string) error {
	var registered bool
	err := a.voip.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM location l WHERE l.username=n.number AND l.domain=$2 AND l.expires > extract(epoch from now())::int)
		FROM voip_numbers n JOIN gitea_users u USING(gitea_user_id)
		WHERE n.number=$1 AND n.enabled AND u.active AND NOT u.prohibit_login`, target, a.cfg.SIPDomain).Scan(&registered)
	if err != nil {
		return errors.New("target not found")
	}
	if !registered {
		return errors.New("target offline")
	}
	return nil
}

func localizedCallError(r *http.Request, err error) string {
	_, t := textFor(r)
	switch err.Error() {
	case "call rate limit":
		return t["call_limit"]
	case "source not found":
		return t["source_not_found"]
	case "source disabled":
		return t["source_disabled"]
	case "source offline":
		return t["source_offline"]
	case "target not found":
		return t["target_not_found"]
	case "target offline":
		return t["target_offline"]
	case "same number":
		return t["same_number"]
	default:
		return err.Error()
	}
}

func (a *app) callTest(w http.ResponseWriter, r *http.Request, s session) {
	id, err := parseID(r)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	number, err := a.ownedCallableNumber(r.Context(), s, id)
	if err == nil {
		err = a.checkCallRate(r.Context(), s.UserID)
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		err = a.originateTestCall(ctx, number)
	}
	if err != nil {
		http.Redirect(w, r, "/?message="+url.QueryEscape(localizedCallError(r, err)), http.StatusSeeOther)
		return
	}
	a.audit(r.Context(), s.UserID, "call.test", number, s.UserID, r, nil)
	_, t := textFor(r)
	http.Redirect(w, r, "/?message="+url.QueryEscape(t["calling_test_prefix"]+number+t["calling_test_suffix"]), http.StatusSeeOther)
}

func (a *app) callNumber(w http.ResponseWriter, r *http.Request, s session) {
	sourceID, err := strconv.ParseInt(r.FormValue("source_id"), 10, 64)
	if err != nil {
		http.Error(w, "bad source", 400)
		return
	}
	target := strings.TrimSpace(r.FormValue("target"))
	source, err := a.ownedCallableNumber(r.Context(), s, sourceID)
	if err == nil && source == target {
		err = errors.New("same number")
	}
	if err == nil {
		err = a.callableTarget(r.Context(), target)
	}
	if err == nil {
		err = a.checkCallRate(r.Context(), s.UserID)
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		err = a.originateClickCall(ctx, source, target)
	}
	if err != nil {
		http.Redirect(w, r, "/?message="+url.QueryEscape(localizedCallError(r, err)), http.StatusSeeOther)
		return
	}
	a.audit(r.Context(), s.UserID, "call.originate", target, s.UserID, r, map[string]any{"source": source, "target": target})
	_, t := textFor(r)
	http.Redirect(w, r, "/?message="+url.QueryEscape(t["calling_prefix"]+source+t["calling_middle"]+target+t["calling_suffix"]), http.StatusSeeOther)
}

func (a *app) home(w http.ResponseWriter, r *http.Request, s session) {
	numbers, err := a.listNumbers(r.Context(), s.UserID)
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	directory, err := a.listDirectory(r.Context())
	if err != nil {
		http.Error(w, "database error", 500)
		return
	}
	hasOnlineSource := false
	for _, n := range numbers {
		if n.Enabled && n.Registered {
			hasOnlineSource = true
			break
		}
	}
	lang, t := textFor(r)
	_ = a.templates.ExecuteTemplate(w, "home.html", homeData{
		Session: s, Lang: lang, T: t, Numbers: numbers, Recordings: a.listUserRecordings(numbers), Directory: directory,
		Limit: a.userLimit(r.Context(), s.UserID), HasOnlineSource: hasOnlineSource,
		Message: r.URL.Query().Get("message"),
	})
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

func (a *app) createNumberFor(ctx context.Context, actor session, targetUID int64, r *http.Request) (int64, string, string, error) {
	if targetUID <= 0 || targetUID > 999999999 {
		return 0, "", "", errors.New("Gitea UID is outside the 9-digit number namespace")
	}
	var active, prohibited bool
	if err := a.voip.QueryRow(ctx, `SELECT active,prohibit_login FROM gitea_users WHERE gitea_user_id=$1`, targetUID).Scan(&active, &prohibited); err != nil {
		return 0, "", "", errors.New("unknown user")
	}
	if !active || prohibited {
		return 0, "", "", errors.New("user is inactive")
	}
	limit := a.userLimit(ctx, targetUID)
	var count int
	if err := a.voip.QueryRow(ctx, `SELECT count(*) FROM voip_numbers WHERE gitea_user_id=$1`, targetUID).Scan(&count); err != nil {
		return 0, "", "", err
	}
	if count >= limit {
		return 0, "", "", fmt.Errorf("number limit reached (%d)", limit)
	}
	slot, err := firstFreeSlot(ctx, a.voip, targetUID)
	if err != nil {
		return 0, "", "", err
	}
	number := fmt.Sprintf("%s%09d%02d", a.cfg.NumberPrefix, targetUID, slot)
	secret, err := randomToken(24)
	if err != nil {
		return 0, "", "", err
	}
	ha1, h256, h512 := digestHashes(number, a.cfg.SIPDomain, secret)
	tx, err := a.voip.Begin(ctx)
	if err != nil {
		return 0, "", "", err
	}
	defer tx.Rollback(ctx)
	var numberID int64
	err = tx.QueryRow(ctx, `INSERT INTO voip_numbers(gitea_user_id,slot,number,ha1,ha1_sha256,ha1_sha512t256) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, targetUID, slot, number, ha1, h256, h512).Scan(&numberID)
	if err != nil {
		return 0, "", "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO subscriber(username,domain,password,ha1,ha1_sha256,ha1_sha512t256) VALUES($1,$2,'',$3,$4,$5) ON CONFLICT(username,domain) DO UPDATE SET ha1=excluded.ha1,ha1_sha256=excluded.ha1_sha256,ha1_sha512t256=excluded.ha1_sha512t256`, number, a.cfg.SIPDomain, ha1, h256, h512)
	if err != nil {
		return 0, "", "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", "", err
	}
	a.audit(ctx, actor.UserID, "number.create", number, targetUID, r, map[string]any{"slot": slot})
	return numberID, number, secret, nil
}

func (a *app) createNumber(w http.ResponseWriter, r *http.Request, s session) {
	numberID, number, secret, err := a.createNumberFor(r.Context(), s, s.UserID, r)
	if err != nil {
		http.Redirect(w, r, "/?message="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	lang, t := textFor(r)
	_ = a.templates.ExecuteTemplate(w, "secret.html", secretData{Session: s, Lang: lang, T: t, NumberID: numberID, Number: number, Secret: secret, SIPURI: "sip:" + number + "@" + a.cfg.SIPDomain, Domain: a.cfg.SIPDomain})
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
	lang, t := textFor(r)
	_ = a.templates.ExecuteTemplate(w, "secret.html", secretData{Session: s, Lang: lang, T: t, NumberID: id, Number: number, Secret: secret, SIPURI: "sip:" + number + "@" + a.cfg.SIPDomain, Domain: a.cfg.SIPDomain})
}

func (a *app) openWrtPage(w http.ResponseWriter, r *http.Request, s session) {
	id, err := parseID(r)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	number, _, err := a.ownedNumber(r.Context(), s, id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	lang, t := textFor(r)
	var page bytes.Buffer
	if err := a.templates.ExecuteTemplate(&page, "openwrt.html", openWrtData{
		Session: s, Lang: lang, T: t, NumberID: id, Number: number, Domain: a.cfg.SIPDomain,
	}); err != nil {
		log.Printf("render openwrt page for number id %d: %v", id, err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(page.Bytes())
}

func openWrtPJSIP(number, secret, domain, transport string) string {
	if transport == "tls" {
		return fmt.Sprintf(`; Generated by VoIP Lab for OpenWrt/Asterisk
; Number: %s

[voip-tls]
type=transport
protocol=tls
bind=0.0.0.0:0
method=tlsv1_2
verify_server=yes
allow_reload=yes
ca_list_file=/etc/ssl/certs/ca-certificates.crt

[%s-auth]
type=auth
auth_type=userpass
username=%s
password=%s

[voip-out-aor]
type=aor
contact=sip:%s:5061;transport=tls
qualify_frequency=30
qualify_timeout=3.0

[voip-out]
type=endpoint
transport=voip-tls
outbound_auth=%s-auth
aors=voip-out-aor
from_user=%s
from_domain=%s
context=from-voip
disallow=all
allow=alaw,ulaw
direct_media=no
rtp_symmetric=yes
force_rport=yes
rewrite_contact=yes
media_encryption=no

[%s-reg]
type=registration
transport=voip-tls
outbound_auth=%s-auth
server_uri=sip:%s:5061;transport=tls
client_uri=sip:%s@%s
contact_user=%s
endpoint=voip-out
line=yes
retry_interval=30
forbidden_retry_interval=300
fatal_retry_interval=300
expiration=600
max_retries=0
`, number, number, number, secret, domain, number, number, domain, number, number, domain, number, domain, number)
	}
	return fmt.Sprintf(`; Generated by VoIP Lab for OpenWrt/Asterisk
; Number: %s

[voip-udp]
type=transport
protocol=udp
bind=0.0.0.0:5060
allow_reload=yes

[%s-auth]
type=auth
auth_type=userpass
username=%s
password=%s

[voip-out-aor]
type=aor
contact=sip:%s:5060
qualify_frequency=30
qualify_timeout=3.0

[voip-out]
type=endpoint
transport=voip-udp
outbound_auth=%s-auth
aors=voip-out-aor
from_user=%s
from_domain=%s
context=from-voip
disallow=all
allow=alaw,ulaw
direct_media=no
rtp_symmetric=yes
force_rport=yes
rewrite_contact=yes
media_encryption=no

[%s-reg]
type=registration
transport=voip-udp
outbound_auth=%s-auth
server_uri=sip:%s:5060
client_uri=sip:%s@%s
contact_user=%s
endpoint=voip-out
line=yes
retry_interval=30
forbidden_retry_interval=300
fatal_retry_interval=300
expiration=600
max_retries=0
`, number, number, number, secret, domain, number, number, domain, number, number, domain, number, domain, number)
}

func openWrtExtensions(number string, line int) string {
	return fmt.Sprintf(`; Generated by VoIP Lab for chan_en75xx

[fxs-line%d]
; Local PCM/FXS echo test (does not use the Internet service).
exten => 9600,1,Answer()
 same => n,Wait(1)
 same => n,Echo()
 same => n,Hangup()

; Send all other numeric dial strings to VoIP Lab.
exten => _X.,1,Set(CALLERID(num)=%s)
 same => n,Dial(PJSIP/${EXTEN}@voip-out,60)
 same => n,Hangup()

[from-voip]
; Calls received for this registration ring the selected physical FXS line.
exten => _X!,1,Dial(EN75XX/%d,60)
 same => n,Hangup()
exten => s,1,Dial(EN75XX/%d,60)
 same => n,Hangup()
`, line, number, line, line)
}

func openWrtEN75xx(number string, line int, country string) string {
	language := "en"
	if country == "br" {
		language = "pt_BR"
	}
	return fmt.Sprintf(`; Generated by VoIP Lab for chan_en75xx

[general]

[line%d]
device          = /dev/en75xx-fxs%d
context         = fxs-line%d
callerid        = "VoIP %s" <%s>
language        = %s
immediate       = no
hardware_dtmf   = no
; The tone zone comes from indications.conf. A continuous dial tone is
; played by the SLIC oscillator, which keeps it off the PCM path and out of
; the DTMF detector; cadenced tones fall back to Asterisk's generator.
hardware_tones  = yes
dialtone_volume = 3500
callprogress_volume = 5000

; Line gains and voice processing are kernel module parameters, not
; en75xx.conf options. See /sys/module/en75xx_slic_si3219x/parameters and
; /sys/module/en75xx_pcm/parameters; dial 604 and 605 to test them.
`, line, line, line, number, number, language)
}

func openWrtReadme(lang, number, domain, transport, country string, line int, hasSecret bool) string {
	port := "5060/UDP"
	if transport == "tls" {
		port = "5061/TLS"
	}
	secretNotePT := "O pjsip.conf contém CHANGE_ME; substitua pelo segredo SIP atual antes de reiniciar o Asterisk."
	secretNoteEN := "pjsip.conf contains CHANGE_ME; replace it with the current SIP secret before restarting Asterisk."
	if hasSecret {
		secretNotePT = "O pjsip.conf já contém o segredo SIP validado. Proteja o arquivo e apague cópias desnecessárias do pacote."
		secretNoteEN = "pjsip.conf already contains the validated SIP secret. Protect the file and remove unnecessary copies of this bundle."
	}
	if lang == "en-US" {
		return fmt.Sprintf(`VoIP Lab - OpenWrt / Asterisk
================================

Number: %s
Server: %s
Transport: %s
FXS line: EN75XX/%d
Tone country: %s

%s

Files
-----
pjsip.conf              SIP registration and endpoint.
extensions.conf          Dialplan: 9600 local echo, other numbers through VoIP Lab, inbound calls to the selected FXS.
en75xx.conf              chan_en75xx physical line configuration.
indications.conf.fragment  Merge the country= line into your existing indications.conf; do not overwrite the distro's tone definitions.

Install
-------
1. Back up /etc/asterisk first.
2. Review the generated files.
3. Install/merge pjsip.conf, extensions.conf and en75xx.conf into /etc/asterisk/.
4. Merge indications.conf.fragment into the [general] section of your existing /etc/asterisk/indications.conf.
5. Restart Asterisk:

   /etc/init.d/asterisk restart

6. Verify:

   asterisk -rx 'module show like en75xx'
   asterisk -rx 'en75xx show lines'
   asterisk -rx 'pjsip show registrations'
   asterisk -rx 'pjsip show endpoint voip-out'

7. Pick up the analog phone and dial 9600 for a local FXS/PCM echo test, 600 for the server-side echo test, 603 for the interactive Radio Garden test, 604 for a 1004 Hz reference tone (earpiece level), or 605 to record 5 seconds and hear it played back (microphone level).
`, number, domain, port, line, strings.ToUpper(country), secretNoteEN)
	}
	return fmt.Sprintf(`VoIP Lab - OpenWrt / Asterisk
================================

Número: %s
Servidor: %s
Transporte: %s
Linha FXS: EN75XX/%d
País dos tons: %s

%s

Arquivos
--------
pjsip.conf               Registro SIP e endpoint.
extensions.conf           Dialplan: 9600 é echo local, demais números vão pelo VoIP Lab e chamadas recebidas tocam a FXS escolhida.
en75xx.conf               Configuração da linha física do chan_en75xx.
indications.conf.fragment Mescle a linha country= no indications.conf existente; não sobrescreva as definições de tons do pacote Asterisk.

Instalação
----------
1. Faça backup de /etc/asterisk.
2. Revise os arquivos gerados.
3. Instale/mescle pjsip.conf, extensions.conf e en75xx.conf em /etc/asterisk/.
4. Mescle indications.conf.fragment na seção [general] do /etc/asterisk/indications.conf existente.
5. Reinicie o Asterisk:

   /etc/init.d/asterisk restart

6. Confira:

   asterisk -rx 'module show like en75xx'
   asterisk -rx 'en75xx show lines'
   asterisk -rx 'pjsip show registrations'
   asterisk -rx 'pjsip show endpoint voip-out'

7. Tire o telefone analógico do gancho e disque 9600 para echo local FXS/PCM; disque 600 para o echo do servidor, 603 para o teste interativo do Radio Garden, 604 para um tom de referência de 1004 Hz (nível do fone) ou 605 para gravar 5 segundos e ouvir de volta (nível do microfone).
`, number, domain, port, line, strings.ToUpper(country), secretNotePT)
}

func buildOpenWrtBundle(lang, number, secret, domain, transport, country string, line int) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	base := "voip-openwrt-" + number + "/"
	files := []struct {
		name string
		body string
		mode int64
	}{
		{"pjsip.conf", openWrtPJSIP(number, secret, domain, transport), 0600},
		{"extensions.conf", openWrtExtensions(number, line), 0644},
		{"en75xx.conf", openWrtEN75xx(number, line, country), 0644},
		{"indications.conf.fragment", "[general]\ncountry = " + country + "\n", 0644},
		{"README.txt", openWrtReadme(lang, number, domain, transport, country, line, secret != "CHANGE_ME"), 0644},
	}
	for _, f := range files {
		data := []byte(f.body)
		if err := tw.WriteHeader(&tar.Header{Name: base + f.name, Mode: f.mode, Size: int64(len(data)), ModTime: time.Unix(0, 0)}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (a *app) openWrtDownload(w http.ResponseWriter, r *http.Request, s session) {
	id, err := parseID(r)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	number, uid, err := a.ownedNumber(r.Context(), s, id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	line, err := strconv.Atoi(strings.TrimSpace(r.FormValue("fxs_line")))
	if err != nil || line < 0 || line > 31 {
		http.Error(w, "invalid FXS line", http.StatusBadRequest)
		return
	}
	transport := strings.ToLower(strings.TrimSpace(r.FormValue("transport")))
	if transport != "udp" && transport != "tls" {
		http.Error(w, "invalid transport", http.StatusBadRequest)
		return
	}
	country := strings.ToLower(strings.TrimSpace(r.FormValue("country")))
	if country != "br" && country != "us" && country != "in" {
		http.Error(w, "invalid country", http.StatusBadRequest)
		return
	}
	secret := r.FormValue("secret")
	if strings.EqualFold(strings.TrimSpace(r.FormValue("mode")), "template") {
		secret = ""
	}
	withSecret := secret != ""
	if !withSecret {
		secret = "CHANGE_ME"
	} else {
		var storedHA1 string
		if err := a.voip.QueryRow(r.Context(), `SELECT ha1 FROM voip_numbers WHERE id=$1`, id).Scan(&storedHA1); err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		ha1, _, _ := digestHashes(number, a.cfg.SIPDomain, secret)
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(storedHA1)), []byte(strings.ToLower(ha1))) != 1 {
			lang, _ := textFor(r)
			if lang == "en-US" {
				http.Error(w, "invalid SIP secret", http.StatusBadRequest)
			} else {
				http.Error(w, "segredo SIP inválido", http.StatusBadRequest)
			}
			return
		}
	}
	lang, _ := textFor(r)
	bundle, err := buildOpenWrtBundle(lang, number, secret, a.cfg.SIPDomain, transport, country, line)
	if err != nil {
		http.Error(w, "bundle generation failed", http.StatusInternalServerError)
		return
	}
	a.audit(r.Context(), s.UserID, "number.openwrt_download", number, uid, r, map[string]any{
		"fxs_line": line, "transport": transport, "country": country, "with_secret": withSecret,
	})
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="voip-openwrt-%s.tar.gz"`, number))
	w.Header().Set("Cache-Control", "no-store, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(bundle)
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
	lang, t := textFor(r)
	_ = a.templates.ExecuteTemplate(w, "admin.html", adminData{Session: s, Lang: lang, T: t, Users: users})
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
	numberID, number, secret, err := a.createNumberFor(r.Context(), s, uid, r)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	lang, t := textFor(r)
	_ = a.templates.ExecuteTemplate(w, "secret.html", secretData{Session: s, Lang: lang, T: t, NumberID: numberID, Number: number, Secret: secret, SIPURI: "sip:" + number + "@" + a.cfg.SIPDomain, Domain: a.cfg.SIPDomain})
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
	if err := a.ensureRadioCatalog(ctx); err != nil {
		log.Printf("Radio Garden catalog initialization: %v", err)
	}
	sipSrv, err := a.startSIPServer(ctx)
	if err != nil {
		log.Fatalf("sipgo server start: %v", err)
	}
	defer sipSrv.close()
	a.sipSrv = sipSrv

	radioListener, err := net.Listen("tcp", cfg.RadioAudioListen)
	if err != nil {
		log.Fatalf("radio AudioSocket listen: %v", err)
	}
	defer radioListener.Close()
	go func() {
		if err := a.serveAudioSocket(radioListener); err != nil {
			log.Printf("radio AudioSocket server stopped: %v", err)
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /radio-media", a.radioMediaWebSocket)
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /language", a.language)
	mux.HandleFunc("GET /oauth/callback", a.oauthCallback)
	mux.HandleFunc("GET /", a.withSession(a.home))
	mux.HandleFunc("POST /logout", a.postOnly(a.logout))
	mux.HandleFunc("POST /numbers", a.postOnly(a.createNumber))
	mux.HandleFunc("POST /numbers/{id}/reset", a.postOnly(a.resetNumber))
	mux.HandleFunc("POST /numbers/{id}/toggle", a.postOnly(a.toggleNumber))
	mux.HandleFunc("POST /numbers/{id}/delete", a.postOnly(a.deleteNumber))
	mux.HandleFunc("POST /numbers/{id}/call-test", a.postOnly(a.callTest))
	mux.HandleFunc("GET /numbers/{id}/openwrt", a.withSession(a.openWrtPage))
	mux.HandleFunc("POST /numbers/{id}/openwrt/download", a.postOnly(a.openWrtDownload))
	mux.HandleFunc("POST /calls", a.postOnly(a.callNumber))
	mux.HandleFunc("GET /recordings/{number}/{file}", a.withSession(a.serveRecording))
	mux.HandleFunc("POST /recordings/{number}/{file}/delete", a.postOnly(a.deleteRecording))
	mux.HandleFunc("GET /radios", a.withSession(a.radiosPage))
	mux.HandleFunc("GET /api/radios", a.withSession(a.radiosAPI))
	mux.HandleFunc("GET /admin", a.withSession(a.admin))
	mux.HandleFunc("POST /admin/limit", a.postOnly(a.adminLimit))
	mux.HandleFunc("POST /admin/numbers", a.postOnly(a.adminCreate))
	mux.HandleFunc("GET /admin/radios", a.withSession(a.radioAdminPage))
	mux.HandleFunc("GET /admin/radios/search", a.withSession(a.radioAdminSearchAPI))
	mux.HandleFunc("POST /admin/radios/add", a.postOnly(a.radioAdminAdd))
	mux.HandleFunc("POST /admin/radios/import", a.postOnly(a.radioAdminImport))
	mux.HandleFunc("POST /admin/radios/{id}/default", a.postOnly(a.radioAdminDefault))
	mux.HandleFunc("POST /admin/radios/{id}/toggle", a.postOnly(a.radioAdminToggle))
	mux.HandleFunc("POST /admin/radios/{id}/delete", a.postOnly(a.radioAdminDelete))

	srv := &http.Server{Addr: cfg.Listen, Handler: securityHeaders(mux), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("voip-api listening on %s", cfg.Listen)
	log.Fatal(srv.ListenAndServe())
}
