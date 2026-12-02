package main

import (
	"context"
	"embed"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed web/admin
var adminFS embed.FS

type App struct {
	cfg     Config
	db      *DB
	passes  *PassStore
	leases  *Leases
	catalog *Catalog
	auth    *AdminAuth
	trip    atomic.Int64 // id текущего рейса, 0 = рейса нет
	started time.Time
}

func NewApp(cfg Config, db *DB) (*App, error) {
	a := &App{cfg: cfg, db: db, started: time.Now()}
	a.leases = NewLeases(cfg.LeasesFile)
	a.passes = NewPassStore(db, a.leases, cfg.PassTTL)
	if err := a.passes.Load(); err != nil {
		return nil, err
	}
	a.catalog = NewCatalog(db, cfg.MediaDir)
	a.auth = NewAdminAuth(cfg.AdminHash, cfg.AdminMaxAttempts, cfg.AdminLockWindow)
	var tripID int64
	_ = db.R.QueryRow(`SELECT COALESCE(MAX(id),0) FROM trips WHERE ended_at IS NULL`).Scan(&tripID)
	a.trip.Store(tripID)
	if err := a.catalog.Scan(); err != nil {
		slog.Error("catalog scan", "err", err)
	}
	return a, nil
}

// Start запускает фоновые задачи: пересканирование каталога, очистку пропусков.
func (a *App) Start(ctx context.Context) {
	go func() {
		t := time.NewTicker(a.cfg.ScanInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := a.catalog.Scan(); err != nil {
					slog.Error("catalog scan", "err", err)
				}
			}
		}
	}()
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.passes.Cleanup()
				a.auth.Cleanup()
			}
		}
	}()
}

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	// Captive Portal
	mux.HandleFunc("/captive/", a.handleCaptive)
	mux.HandleFunc("POST /api/portal/accept", a.handlePortalAccept)
	mux.HandleFunc("GET /api/portal/status", a.handlePortalStatus)
	mux.HandleFunc("GET /api/capport", a.handleCapport)

	// Портал
	mux.HandleFunc("GET /api/catalog", a.handleCatalog)
	mux.HandleFunc("GET /api/titles/{id}", a.handleTitle)
	mux.HandleFunc("POST /api/devices", a.handleRegisterDevice)
	mux.HandleFunc("GET /api/progress", a.handleGetProgress)
	mux.HandleFunc("POST /api/progress", a.handleSaveProgress)
	mux.HandleFunc("POST /api/events", a.handleEvent)

	// Админка: страницы и API только под секретным путём
	ap := "/" + a.cfg.AdminPath
	sub, _ := fs.Sub(adminFS, "web/admin")
	static := http.StripPrefix(ap+"/", http.FileServer(http.FS(sub)))
	mux.Handle("GET "+ap+"/", noStore(static))
	mux.HandleFunc("POST "+ap+"/api/login", a.handleAdminLogin)
	mux.HandleFunc("POST "+ap+"/api/logout", a.handleAdminLogout)
	mux.Handle("GET "+ap+"/api/me", a.requireAdmin(a.handleAdminMe))
	mux.Handle("GET "+ap+"/api/stats", a.requireAdmin(a.handleAdminStats))
	mux.Handle("GET "+ap+"/api/monitor", a.requireAdmin(a.handleAdminMonitor))
	mux.Handle("GET "+ap+"/api/trips", a.requireAdmin(a.handleAdminTrips))
	mux.Handle("POST "+ap+"/api/trips/start", a.requireAdmin(a.handleAdminTripStart))
	mux.Handle("POST "+ap+"/api/trips/stop", a.requireAdmin(a.handleAdminTripStop))
	mux.Handle("GET "+ap+"/api/titles", a.requireAdmin(a.handleAdminTitles))
	mux.Handle("POST "+ap+"/api/titles/{id}/visibility", a.requireAdmin(a.handleAdminVisibility))
	mux.Handle("POST "+ap+"/api/rescan", a.requireAdmin(a.handleAdminRescan))
	mux.Handle("GET "+ap+"/api/export.csv", a.requireAdmin(a.handleAdminExport))
	mux.HandleFunc("GET "+ap, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ap+"/", http.StatusFound)
	})

	if a.cfg.StaticDir != "" {
		// Режим разработки без nginx: фронтенд, /media и маршрутизация по Host
		return a.devHandler(mux)
	}
	return logRequests(mux)
}

func noStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		h.ServeHTTP(sw, r)
		if sw.code >= 500 {
			slog.Error("http", "method", r.Method, "path", r.URL.Path, "code", sw.code, "dur", time.Since(start))
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

func (a *App) isPortalHost(h string) bool {
	h = hostOnly(h)
	return h == "" || h == strings.ToLower(a.cfg.PortalHost) || h == a.cfg.PortalIP || h == "localhost" || h == "127.0.0.1"
}

// devHandler повторяет логику nginx для локального запуска: go run . с STATIC_DIR.
func (a *App) devHandler(mux *http.ServeMux) http.Handler {
	www := http.FileServer(http.Dir(a.cfg.StaticDir))
	media := http.StripPrefix("/media/", http.FileServer(http.Dir(a.cfg.MediaDir)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.isPortalHost(r.Host) {
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/captive" + r.URL.Path
			mux.ServeHTTP(w, r2)
			return
		}
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/api/"), strings.HasPrefix(p, "/"+a.cfg.AdminPath):
			mux.ServeHTTP(w, r)
		case isProbePath(p):
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/captive" + p
			mux.ServeHTTP(w, r2)
		case strings.HasPrefix(p, "/media/"):
			if strings.HasSuffix(p, ".m3u8") {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			} else if strings.HasSuffix(p, ".ts") {
				w.Header().Set("Content-Type", "video/mp2t")
			}
			media.ServeHTTP(w, r)
		default:
			// try_files $uri $uri.html /index.html
			clean := filepath.Clean(p)
			if clean == "/" || fileExists(filepath.Join(a.cfg.StaticDir, clean)) {
				www.ServeHTTP(w, r)
				return
			}
			if fileExists(filepath.Join(a.cfg.StaticDir, clean+".html")) {
				http.ServeFile(w, r, filepath.Join(a.cfg.StaticDir, clean+".html"))
				return
			}
			http.ServeFile(w, r, filepath.Join(a.cfg.StaticDir, "index.html"))
		}
	})
}
