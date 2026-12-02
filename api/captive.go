package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Хранилище IP, прошедших портал
// ---------------------------------------------------------------------------

type pass struct {
	DeviceID string
	MAC      string
	Until    time.Time
}

type PassStore struct {
	db     *DB
	leases *Leases
	ttl    time.Duration
	mu     sync.RWMutex
	m      map[string]pass
}

func NewPassStore(db *DB, l *Leases, ttl time.Duration) *PassStore {
	return &PassStore{db: db, leases: l, ttl: ttl, m: map[string]pass{}}
}

func (s *PassStore) Load() error {
	rows, err := s.db.R.Query(`SELECT ip, device_id, mac, until FROM portal_passes WHERE until > ?`, now())
	if err != nil {
		return err
	}
	defer rows.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for rows.Next() {
		var ip, dev, mac string
		var until int64
		if err := rows.Scan(&ip, &dev, &mac, &until); err != nil {
			return err
		}
		s.m[ip] = pass{DeviceID: dev, MAC: mac, Until: time.Unix(until, 0)}
	}
	return rows.Err()
}

// Grant помечает IP как прошедший портал на ttl.
func (s *PassStore) Grant(ip, deviceID string) time.Time {
	until := time.Now().Add(s.ttl)
	mac := s.leases.MACFor(ip)
	s.mu.Lock()
	s.m[ip] = pass{DeviceID: deviceID, MAC: mac, Until: until}
	s.mu.Unlock()
	_, err := s.db.W.Exec(`INSERT INTO portal_passes(ip, device_id, mac, until) VALUES(?,?,?,?)
		ON CONFLICT(ip) DO UPDATE SET device_id=excluded.device_id, mac=excluded.mac, until=excluded.until`,
		ip, deviceID, mac, until.Unix())
	if err != nil {
		slog.Error("save pass", "err", err)
	}
	return until
}

// Check: прошёл ли IP портал. Если известен MAC аренды и он сменился
// (IP достался другому устройству), пропуск недействителен.
func (s *PassStore) Check(ip string) (bool, time.Time) {
	s.mu.RLock()
	p, ok := s.m[ip]
	s.mu.RUnlock()
	if !ok || time.Now().After(p.Until) {
		return false, time.Time{}
	}
	if p.MAC != "" {
		if cur := s.leases.MACFor(ip); cur != "" && cur != p.MAC {
			return false, time.Time{}
		}
	}
	return true, p.Until
}

func (s *PassStore) Cleanup() {
	t := time.Now()
	s.mu.Lock()
	for ip, p := range s.m {
		if t.After(p.Until) {
			delete(s.m, ip)
		}
	}
	s.mu.Unlock()
	_, _ = s.db.W.Exec(`DELETE FROM portal_passes WHERE until < ?`, t.Unix())
}

// ---------------------------------------------------------------------------
// Ответы на проверки подключения ОС
// ---------------------------------------------------------------------------

const appleSuccess = "<HTML><HEAD><TITLE>Success</TITLE></HEAD><BODY>Success</BODY></HTML>"

var appleHosts = map[string]bool{
	"captive.apple.com": true, "www.apple.com": true, "apple.com": true,
	"www.appleiphonecell.com": true, "www.itools.info": true, "www.ibook.info": true,
	"www.airport.us": true, "www.thinkdifferent.us": true,
}

func isProbePath(p string) bool {
	switch strings.ToLower(p) {
	case "/generate_204", "/gen_204", "/hotspot-detect.html", "/connecttest.txt", "/ncsi.txt",
		"/success.txt", "/canonical.html", "/library/test/success.html":
		return true
	}
	return false
}

type probeKind int

const (
	probeUnknown probeKind = iota
	probe204
	probeApple
	probeMSConnect
	probeMSNCSI
	probeFirefoxTxt
	probeFirefoxCanon
	probeNM // NetworkManager (GNOME/Debian)
)

func classifyProbe(host, path, ua string) probeKind {
	host = hostOnly(host)
	p := strings.ToLower(path)
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	switch {
	case strings.HasSuffix(p, "/generate_204") || strings.HasSuffix(p, "/gen_204"):
		return probe204
	case strings.Contains(host, "msftconnecttest.com") || p == "/connecttest.txt":
		return probeMSConnect
	case strings.Contains(host, "msftncsi.com") || p == "/ncsi.txt":
		return probeMSNCSI
	case host == "detectportal.firefox.com" || p == "/success.txt" || p == "/canonical.html":
		if strings.HasSuffix(p, "canonical.html") {
			return probeFirefoxCanon
		}
		return probeFirefoxTxt
	case appleHosts[host] || p == "/hotspot-detect.html" || p == "/library/test/success.html" ||
		strings.Contains(ua, "CaptiveNetworkSupport"):
		return probeApple
	case host == "nmcheck.gnome.org" || host == "network-test.debian.org" || host == "fedoraproject.org":
		return probeNM
	case host == "connectivity-check.ubuntu.com":
		return probe204
	}
	return probeUnknown
}

func writeProbeSuccess(w http.ResponseWriter, k probeKind) bool {
	h := w.Header()
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
	switch k {
	case probe204:
		w.WriteHeader(http.StatusNoContent)
	case probeApple:
		h.Set("Content-Type", "text/html")
		w.WriteHeader(200)
		fmt.Fprint(w, appleSuccess)
	case probeMSConnect:
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		fmt.Fprint(w, "Microsoft Connect Test")
	case probeMSNCSI:
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		fmt.Fprint(w, "Microsoft NCSI")
	case probeFirefoxTxt:
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		fmt.Fprint(w, "success\n")
	case probeFirefoxCanon:
		h.Set("Content-Type", "text/html")
		w.WriteHeader(200)
		fmt.Fprint(w, `<meta http-equiv="refresh" content="0;url=https://support.mozilla.org/kb/captive-portal"/>`)
	case probeNM:
		h.Set("Content-Type", "text/plain")
		h.Set("X-NetworkManager-Status", "online")
		w.WriteHeader(200)
		fmt.Fprint(w, "NetworkManager is online\n")
	default:
		return false
	}
	return true
}

// handleCaptive получает все запросы к «чужим» хостам (wildcard DNS).
// Не прошёл портал -> 302 на /welcome. Прошёл -> ответ, который ждёт ОС.
func (a *App) handleCaptive(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/captive")
	if path == "" {
		path = "/"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	ip := a.clientIP(r)
	ua := r.UserAgent()
	ok, _ := a.passes.Check(ip)
	kind := classifyProbe(host, path, ua)

	slog.Info("captive", "ip", ip, "host", hostOnly(host), "path", clampStr(path, 120), "passed", ok, "probe", kind != probeUnknown, "ua", clampStr(ua, 120))

	if ok {
		if writeProbeSuccess(w, kind) {
			return
		}
		// Обычный браузерный запрос к чужому сайту — показываем портал
		redirect(w, a.cfg.PortalBaseURL+"/")
		return
	}
	redirect(w, a.cfg.PortalBaseURL+"/welcome")
}

func redirect(w http.ResponseWriter, to string) {
	h := w.Header()
	h.Set("Location", to)
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate")
	h.Set("Pragma", "no-cache")
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusFound)
	fmt.Fprintf(w, `<!doctype html><html><head><meta http-equiv="refresh" content="0;url=%s"></head><body><a href="%s">Портал</a></body></html>`, to, to)
}

// POST /api/portal/accept — нажатие «Продолжить»
func (a *App) handlePortalAccept(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"device_id"`
	}
	_ = readJSON(r, &req)
	if !uuidRe.MatchString(req.DeviceID) {
		req.DeviceID = ""
	}
	ip := a.clientIP(r)
	until := a.passes.Grant(ip, req.DeviceID)
	a.logEvent(req.DeviceID, ip, "portal_accept", "", "", clampStr(r.UserAgent(), 300))
	slog.Info("portal accept", "ip", ip, "device", req.DeviceID)
	writeJSON(w, 200, map[string]any{"ok": true, "until": until.Unix(), "home": "/"})
}

func (a *App) handlePortalStatus(w http.ResponseWriter, r *http.Request) {
	ok, until := a.passes.Check(a.clientIP(r))
	resp := map[string]any{"passed": ok}
	if ok {
		resp["until"] = until.Unix()
	}
	writeJSON(w, 200, resp)
}

// GET /api/capport — Captive Portal API (RFC 8908), адрес отдаётся опцией DHCP 114.
func (a *App) handleCapport(w http.ResponseWriter, r *http.Request) {
	ok, until := a.passes.Check(a.clientIP(r))
	resp := map[string]any{
		"captive":         !ok,
		"user-portal-url": a.cfg.PortalBaseURL + "/welcome",
		"venue-info-url":  a.cfg.PortalBaseURL + "/",
	}
	if ok {
		resp["seconds-remaining"] = int64(time.Until(until).Seconds())
		resp["can-extend-session"] = true
	}
	w.Header().Set("Content-Type", "application/captive+json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(200)
	_ = jsonEncode(w, resp)
}
