package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Формат хеша: pbkdf2-sha256:<итерации>:<соль base64url>:<хеш base64url>
// (без символа $, чтобы не ломать подстановку переменных в .env у Docker Compose)
const defaultPBKDF2Iter = 600_000

func HashPassword(pw string, iter int) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, iter, 32)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return fmt.Sprintf("pbkdf2-sha256:%d:%s:%s", iter, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

func VerifyPassword(encoded, pw string) (bool, error) {
	parts := strings.Split(encoded, ":")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false, errors.New("неверный формат ADMIN_PASSWORD_HASH")
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 {
		return false, errors.New("неверное число итераций")
	}
	enc := base64.RawURLEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false, errors.New("неверная кодировка хеша")
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

type failRec struct {
	count int
	first time.Time
}

type AdminAuth struct {
	hash        string
	maxAttempts int
	window      time.Duration
	mu          sync.Mutex
	fails       map[string]*failRec // по IP
	globalFails []time.Time
	sessions    map[string]time.Time
}

const sessionTTL = 12 * time.Hour
const cookieName = "tp_admin"

func NewAdminAuth(hash string, max int, window time.Duration) *AdminAuth {
	if max < 1 {
		max = 5
	}
	return &AdminAuth{hash: hash, maxAttempts: max, window: window, fails: map[string]*failRec{}, sessions: map[string]time.Time{}}
}

// locked: заблокирован ли IP (или вход вообще — при массовом переборе с разных IP).
func (a *AdminAuth) locked(ip string) (bool, time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := time.Now()
	if f, ok := a.fails[ip]; ok {
		if t.Sub(f.first) > a.window {
			delete(a.fails, ip)
		} else if f.count >= a.maxAttempts {
			return true, a.window - t.Sub(f.first)
		}
	}
	// Глобальный лимит: 10 x maxAttempts неудач за окно
	keep := a.globalFails[:0]
	for _, ft := range a.globalFails {
		if t.Sub(ft) <= a.window {
			keep = append(keep, ft)
		}
	}
	a.globalFails = keep
	if len(a.globalFails) >= a.maxAttempts*10 {
		return true, a.window - t.Sub(a.globalFails[0])
	}
	return false, 0
}

func (a *AdminAuth) fail(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.fails[ip]
	if !ok || time.Since(f.first) > a.window {
		f = &failRec{first: time.Now()}
		a.fails[ip] = f
	}
	f.count++
	a.globalFails = append(a.globalFails, time.Now())
}

func (a *AdminAuth) success(ip string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.fails, ip)
	tok := randToken(32)
	a.sessions[tok] = time.Now().Add(sessionTTL)
	return tok
}

func (a *AdminAuth) valid(tok string) bool {
	if tok == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[tok]
	if !ok || time.Now().After(exp) {
		delete(a.sessions, tok)
		return false
	}
	return true
}

func (a *AdminAuth) logout(tok string) {
	a.mu.Lock()
	delete(a.sessions, tok)
	a.mu.Unlock()
}

func (a *AdminAuth) Cleanup() {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := time.Now()
	for k, exp := range a.sessions {
		if t.After(exp) {
			delete(a.sessions, k)
		}
	}
	for ip, f := range a.fails {
		if t.Sub(f.first) > a.window {
			delete(a.fails, ip)
		}
	}
}

func (a *App) requireAdmin(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil || !a.auth.valid(c.Value) {
			writeErr(w, 401, "unauthorized")
			return
		}
		h(w, r)
	})
}

func (a *App) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	ip := a.clientIP(r)
	if lk, left := a.auth.locked(ip); lk {
		w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
		writeErr(w, 429, fmt.Sprintf("Слишком много попыток. Повторите через %d мин.", int(left.Minutes())+1))
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	_ = readJSON(r, &req)
	if a.auth.hash == "" {
		writeErr(w, 503, "Пароль не настроен: задайте ADMIN_PASSWORD_HASH в .env")
		return
	}
	ok, err := VerifyPassword(a.auth.hash, req.Password)
	if err != nil {
		slog.Error("admin hash", "err", err)
		writeErr(w, 500, err.Error())
		return
	}
	if !ok {
		a.auth.fail(ip)
		a.logEvent("", ip, "admin_login_fail", "", "", "")
		slog.Warn("admin login failed", "ip", ip)
		time.Sleep(500 * time.Millisecond)
		writeErr(w, 401, "Неверный пароль")
		return
	}
	tok := a.auth.success(ip)
	a.logEvent("", ip, "admin_login", "", "", "")
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: tok, Path: "/" + a.cfg.AdminPath + "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds()),
	})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.auth.logout(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/" + a.cfg.AdminPath + "/", MaxAge: -1})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) handleAdminMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true, "trip_id": a.trip.Load()})
}
